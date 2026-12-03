package resolver

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/docker-secret-operator/dso/internal/audit"
	"strings"

	"github.com/docker-secret-operator/dso/internal/compose"
	"github.com/docker-secret-operator/dso/pkg/vault"
	"github.com/docker/docker/client"
	"gopkg.in/yaml.v3"
)

type AgentSeed struct {
	ProjectName string
	SecretPool  map[string]string
	Services    map[string]ServiceSecrets
}

type ServiceSecrets struct {
	UID         int
	GID         int
	EnvSecrets  map[string]string
	FileSecrets map[string]string // path → hash
	// FileRefs names the secret ("<project>/<path>") behind each file destination, so that a later
	// delivery can be authorized for exactly that secret. It holds no value.
	FileRefs map[string]string
}

// hashSecret creates a deterministic hash for deduplication in the SecretPool.
func hashSecret(project, path, value string) string {
	data := fmt.Sprintf("%s:%s:%s", project, path, value)
	return fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
}

// parseURIPath resolves the target project and path from a URI path.
// If the path contains no slash, it defaults to the given fallback project.
func parseURIPath(uriPath, fallbackProject string) (string, string, error) {
	parts := strings.SplitN(uriPath, "/", 2)
	var project, path string

	if len(parts) == 1 {
		project = fallbackProject
		path = parts[0]
	} else {
		project = parts[0]
		path = parts[1]
	}

	project = strings.TrimSpace(project)
	path = strings.TrimSpace(path)

	if project == "" || path == "" {
		return "", "", fmt.Errorf("invalid URI format: project or path is empty")
	}

	return project, path, nil
}

// ResolveCompose traverses a parsed Docker Compose YAML AST, detects DSO URIs,
// fetches secrets from the Vault, mutates the AST in-place, and builds the AgentSeed.
func ResolveCompose(ctx context.Context, cli *client.Client, root *yaml.Node, v *vault.Vault, composeProject string) (*yaml.Node, *AgentSeed, error) {
	return ResolveComposeFrom(ctx, cli, root, localFetcher(v), composeProject)
}

// SecretFetcher returns the value of one vault secret for one destination, under an authorization.
type SecretFetcher func(project, path, destination string) (string, error)

// localFetcher reads an opened vault of this process, authorized by its own audit writer.
func localFetcher(v *vault.Vault) SecretFetcher {
	return func(project, path, destination string) (value string, err error) {
		err = audit.ReleaseSecretScoped(context.Background(), "agent", project, path, destination, func(context.Context) (string, error) {
			sec, gerr := v.Get(project, path)
			if gerr != nil {
				return audit.SecretAcquisitionFailed, gerr
			}
			value = sec.Value
			return audit.SecretDelivered, nil
		})
		return value, err
	}
}

// ResolveComposeFrom is ResolveCompose over any authorized secret source.
func ResolveComposeFrom(ctx context.Context, cli *client.Client, root *yaml.Node, fetch SecretFetcher, composeProject string) (*yaml.Node, *AgentSeed, error) {
	if root == nil {
		return nil, nil, fmt.Errorf("root node is nil")
	}

	if root.Kind == yaml.DocumentNode && len(root.Content) > 0 {
		root = root.Content[0]
	}
	if root.Kind != yaml.MappingNode {
		return nil, nil, fmt.Errorf("expected mapping node at yaml root")
	}

	servicesNode := compose.GetMapValue(root, "services")
	if servicesNode == nil || servicesNode.Kind != yaml.MappingNode {
		// Nothing to resolve
		return root, &AgentSeed{ProjectName: composeProject}, nil
	}

	seed := &AgentSeed{
		ProjectName: composeProject,
		SecretPool:  make(map[string]string),
		Services:    make(map[string]ServiceSecrets),
	}

	for i := 0; i+1 < len(servicesNode.Content); i += 2 {
		if servicesNode.Content[i] == nil || servicesNode.Content[i+1] == nil {
			continue
		}
		serviceName := servicesNode.Content[i].Value
		serviceBody := servicesNode.Content[i+1]

		if serviceBody.Kind != yaml.MappingNode {
			continue
		}

		userNode := compose.GetMapValue(serviceBody, "user")
		uid, gid := 0, 0
		if userNode != nil && userNode.Kind == yaml.ScalarNode {
			uid, gid = compose.ExtractUIDGID(userNode.Value)
		}

		serviceSecrets := ServiceSecrets{
			UID:         uid,
			GID:         gid,
			EnvSecrets:  make(map[string]string),
			FileSecrets: make(map[string]string),
			FileRefs:    make(map[string]string),
		}

		envNode := compose.GetMapValue(serviceBody, "environment")
		if envNode != nil {
			if err := resolveEnvironment(envNode, fetch, composeProject, serviceName, &serviceSecrets, seed); err != nil {
				return nil, nil, fmt.Errorf("service '%s': %w", serviceName, err)
			}
		}

		// Inject tmpfs if the service requires file secrets
		if len(serviceSecrets.FileSecrets) > 0 {
			compose.AddTmpfsMount(serviceBody)
		}

		if len(serviceSecrets.EnvSecrets) > 0 || len(serviceSecrets.FileSecrets) > 0 {
			seed.Services[serviceName] = serviceSecrets
		}

		// Reliability fix: if using dsofile://, wrap the command/entrypoint to wait for secrets
		if len(serviceSecrets.FileSecrets) > 0 {
			// Zero-Config: Inspect image to find original entrypoint if not in compose
			imageNode := compose.GetMapValue(serviceBody, "image")
			var origEntrypoint, origCmd []string
			if imageNode != nil && imageNode.Kind == yaml.ScalarNode && cli != nil {
				img, err := cli.ImageInspect(ctx, imageNode.Value)
				if err == nil {
					origEntrypoint = img.Config.Entrypoint
					origCmd = img.Config.Cmd
				}
			}
			wrapCommandWithWait(serviceBody, serviceName, serviceSecrets.FileSecrets, origEntrypoint, origCmd)
		}
	}

	return root, seed, nil
}

func resolveEnvironment(envNode *yaml.Node, fetch SecretFetcher, composeProject, serviceName string, serviceSecrets *ServiceSecrets, seed *AgentSeed) error {
	switch envNode.Kind {
	case yaml.MappingNode:
		for i := 0; i+1 < len(envNode.Content); i += 2 {
			keyNode := envNode.Content[i]
			valNode := envNode.Content[i+1]
			if keyNode == nil || valNode == nil {
				continue
			}

			if valNode.Kind != yaml.ScalarNode {
				continue
			}

			newVal, handled, err := processSecretURI(valNode.Value, fetch, composeProject, serviceName, keyNode.Value, serviceSecrets, seed)
			if err != nil {
				return err
			}
			if handled {
				valNode.Value = newVal
			}
		}

	case yaml.SequenceNode:
		for _, itemNode := range envNode.Content {
			if itemNode.Kind != yaml.ScalarNode {
				continue
			}

			parts := strings.SplitN(itemNode.Value, "=", 2)
			if len(parts) != 2 {
				continue // Skip invalid env list entries
			}

			key := parts[0]
			val := parts[1]

			newVal, handled, err := processSecretURI(val, fetch, composeProject, serviceName, key, serviceSecrets, seed)
			if err != nil {
				return err
			}
			if handled {
				itemNode.Value = fmt.Sprintf("%s=%s", key, newVal)
			}
		}
	}

	return nil
}

// deliveryScope binds one release to its destination: the Compose project, service and environment key.
func deliveryScope(composeProject, serviceName, key string) string {
	return "compose:" + composeProject + "/" + serviceName + "/" + key
}

func processSecretURI(uri string, fetch SecretFetcher, composeProject, serviceName, key string, serviceSecrets *ServiceSecrets, seed *AgentSeed) (string, bool, error) {
	if strings.HasPrefix(uri, "dso://") {
		uriPath := strings.TrimPrefix(uri, "dso://")

		targetProject, secretPath, err := parseURIPath(uriPath, composeProject)
		if err != nil {
			return "", false, fmt.Errorf("env key '%s': %w", key, err)
		}

		if fetch == nil {
			return "", false, fmt.Errorf("env key '%s': no secret source", key)
		}
		value, ferr := fetch(targetProject, secretPath, deliveryScope(composeProject, serviceName, key))
		if ferr != nil {
			return "", false, fmt.Errorf("env key '%s': %w", key, ferr)
		}

		// Secure logging: remove sensitive URI path from stdout
		fmt.Printf("⚠️  WARNING: Service '%s' is injecting a secret into environment variable '%s' via dso:// (Environment injection). This is visible in docker inspect.\n", serviceName, key)

		poolHash := hashSecret(targetProject, secretPath, value)
		seed.SecretPool[poolHash] = value
		serviceSecrets.EnvSecrets[key] = poolHash

		return value, true, nil

	} else if strings.HasPrefix(uri, "dsofile://") {
		uriPath := strings.TrimPrefix(uri, "dsofile://")

		targetProject, secretPath, err := parseURIPath(uriPath, composeProject)
		if err != nil {
			return "", false, fmt.Errorf("env key '%s': %w", key, err)
		}

		if fetch == nil {
			return "", false, fmt.Errorf("env key '%s': no secret source", key)
		}
		value, ferr := fetch(targetProject, secretPath, deliveryScope(composeProject, serviceName, key))
		if ferr != nil {
			return "", false, fmt.Errorf("env key '%s': %w", key, ferr)
		}

		// Generate deterministic file name: <service>_<hash(project:path)[:16]>
		hashInput := fmt.Sprintf("%s:%s", targetProject, secretPath)
		pathHash := fmt.Sprintf("%x", sha256.Sum256([]byte(hashInput)))[:16]
		fileName := fmt.Sprintf("%s_%s", serviceName, pathHash)
		filePath := fmt.Sprintf("/run/secrets/dso/%s", fileName)

		poolHash := hashSecret(targetProject, secretPath, value)
		seed.SecretPool[poolHash] = value
		serviceSecrets.FileSecrets[filePath] = poolHash
		serviceSecrets.FileRefs[filePath] = targetProject + "/" + secretPath

		return filePath, true, nil
	}

	return "", false, nil
}

func wrapCommandWithWait(serviceNode *yaml.Node, serviceName string, fileSecrets map[string]string, origEntrypoint, origCmd []string) {
	// Build a list of files to wait for
	var files []string
	for path := range fileSecrets {
		files = append(files, path)
	}

	// We'll use a simple shell loop. Most official images have /bin/sh.
	waitCmd := "until "
	for i, f := range files {
		if i > 0 {
			waitCmd += " && "
		}
		waitCmd += fmt.Sprintf("[ -f %s ]", shellQuote(f))
	}
	waitCmd += "; do sleep 0.1; done; "

	// Try to find 'command' first
	commandNode := compose.GetMapValue(serviceNode, "command")
	if commandNode != nil {
		switch commandNode.Kind {
		case yaml.ScalarNode:
			*commandNode = shellCommandNode(waitCmd + commandNode.Value)
		case yaml.SequenceNode:
			var parts []string
			for _, item := range commandNode.Content {
				parts = append(parts, item.Value)
			}
			*commandNode = *execArgvNode(waitCmd, parts)
		}
		return
	}

	// If no command is found in the compose file, we use the inspected image defaults.
	if commandNode == nil {
		var finalCmd []string
		if len(origEntrypoint) > 0 {
			finalCmd = append(finalCmd, origEntrypoint...)
		}
		if len(origCmd) > 0 {
			finalCmd = append(finalCmd, origCmd...)
		}

		if len(finalCmd) > 0 {
			newCommandNode := execArgvNode(waitCmd, finalCmd)
			compose.SetMapValue(serviceNode, "command", newCommandNode)
		} else {
			fmt.Printf("💡 INFO: Service '%s' is using dsofile:// but has no 'command' and image defaults are empty. Ensure entrypoint handles wait.\n", serviceName)
		}
	}
}

func shellCommandNode(script string) yaml.Node {
	return yaml.Node{
		Kind: yaml.SequenceNode,
		Tag:  "!!seq",
		Content: []*yaml.Node{
			stringNode("sh"),
			stringNode("-c"),
			stringNode(script),
		},
	}
}

func execArgvNode(prefix string, argv []string) *yaml.Node {
	node := &yaml.Node{
		Kind: yaml.SequenceNode,
		Tag:  "!!seq",
		Content: []*yaml.Node{
			stringNode("sh"),
			stringNode("-c"),
			stringNode(prefix + `exec "$@"`),
			stringNode("dso-entrypoint"),
		},
	}
	for _, arg := range argv {
		node.Content = append(node.Content, stringNode(arg))
	}
	return node
}

func stringNode(value string) *yaml.Node {
	return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: value}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
