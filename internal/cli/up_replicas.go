package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/docker-secret-operator/dso/internal/resolver"
	"gopkg.in/yaml.v3"
)

// expectedReplicas returns how many containers each service with file secrets is expected to start with, from the
// Compose configuration that is piped to compose and any --scale arguments. A configuration for which the number
// cannot be established is refused before compose runs.
func expectedReplicas(root *yaml.Node, seed *resolver.AgentSeed, args []string) (map[string]int, error) {
	var doc struct {
		Services map[string]struct {
			Scale    yaml.Node `yaml:"scale"`
			Profiles []string  `yaml:"profiles"`
			Extends  yaml.Node `yaml:"extends"`
			Deploy   struct {
				Mode     string    `yaml:"mode"`
				Replicas yaml.Node `yaml:"replicas"`
			} `yaml:"deploy"`
		} `yaml:"services"`
	}
	if err := root.Decode(&doc); err != nil {
		return nil, fmt.Errorf("reading the compose services: %w", err)
	}
	scaled, err := scaleArgs(args)
	if err != nil {
		return nil, err
	}
	expected := map[string]int{}
	for name, secrets := range seed.Services {
		if len(secrets.FileSecrets) == 0 {
			continue
		}
		svc, ok := doc.Services[name]
		refuse := func(why string) error {
			return fmt.Errorf("unsupported for file secret delivery: service %q %s, so its initial containers cannot be established", name, why)
		}
		switch {
		case !ok:
			return nil, refuse("is not in the compose file")
		case svc.Extends.Kind != 0:
			return nil, refuse("uses extends")
		case len(svc.Profiles) > 0:
			return nil, refuse("belongs to a profile")
		case svc.Deploy.Mode != "" && svc.Deploy.Mode != "replicated":
			return nil, refuse("uses deploy.mode " + svc.Deploy.Mode)
		}
		n := 1
		for _, node := range []yaml.Node{svc.Scale, svc.Deploy.Replicas} {
			if node.Kind == 0 {
				continue
			}
			v, err := strconv.Atoi(node.Value)
			if err != nil || v < 0 {
				return nil, refuse("has a replica count that is not a literal number")
			}
			n = v
		}
		if v, ok := scaled[name]; ok {
			n = v
		}
		if n > 0 {
			expected[name] = n
		}
	}
	return expected, nil
}

// scaleArgs reads --scale service=n and --scale=service=n.
func scaleArgs(args []string) (map[string]int, error) {
	out := map[string]int{}
	for i := 0; i < len(args); i++ {
		value, ok := strings.CutPrefix(args[i], "--scale=")
		if !ok {
			if args[i] != "--scale" || i+1 >= len(args) {
				continue
			}
			i++
			value = args[i]
		}
		name, count, found := strings.Cut(value, "=")
		n, err := strconv.Atoi(count)
		if !found || err != nil || n < 0 {
			return nil, fmt.Errorf("invalid --scale value %q", value)
		}
		out[name] = n
	}
	return out, nil
}
