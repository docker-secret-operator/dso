package watcher

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// Compose rotation (OD-D34). A Compose service is rotated by replacing each authorized container from its
// own inspected configuration, which is the operation-scoped, immutable representation that is executed:
// compose files, overrides, profiles and interpolation inputs are neither read nor re-evaluated, so a later
// change to them cannot alter what runs, and 'docker compose up' (with its orphan removal and dependency
// recreation) is never invoked. Applying a changed Compose file stays an operator action.
//
// That is only correct when the rotated values reach the container through exactly the mapped environment
// variables or managed secret files. A container that consumes a value indirectly (interpolated into another
// variable, a label or the command) cannot be updated this way and is refused before any change.

// ErrComposeNotReplaceable: the Compose service cannot be rotated by replacing this container.
var ErrComposeNotReplaceable = errors.New("compose service cannot be rotated by container replacement")

const composeProjectLabel = "com.docker.compose.project"

// minDerivedValueLen is the shortest old value searched for inside other settings; shorter values are
// compared for equality only, so that a trivial value does not match unrelated text.
const minDerivedValueLen = 6

func isComposeTarget(target *TargetContainer, inspect container.InspectResponse) bool {
	return target.ComposePath != "" || (inspect.Config != nil && inspect.Config.Labels[composeProjectLabel] != "")
}

// composeReplaceable reports why a Compose container cannot be replaced (nil for non-Compose containers and
// for replaceable ones). Everything it needs must be established: a missing configuration, mapping or
// identity refuses. Errors name secrets and settings, never values.
//
// The supported contract is exactly: mapped environment variables and mapped secret files. Copies that the
// application or the operator derived from a value (encoded, hashed, concatenated and then transformed) are
// not DSO-managed and are not rotated. The plaintext search below catches obvious indirect consumers; its
// finding nothing is not evidence that no derived copy exists.
func (r *ReloaderController) composeReplaceable(target *TargetContainer, inspect container.InspectResponse) error {
	if !isComposeTarget(target, inspect) {
		return nil
	}
	refuse := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrComposeNotReplaceable}, args...)...)
	}
	switch {
	case r.Config == nil:
		return refuse("the agent configuration is unavailable")
	case inspect.Config == nil || inspect.ContainerJSONBase == nil || inspect.ID == "" || inspect.HostConfig == nil:
		return refuse("the container identity or configuration is unavailable")
	case len(target.Secrets) == 0:
		return refuse("the container names no managed secret")
	}
	if err := preservableVolumes(inspect); err != nil {
		return refuse("%s", err)
	}
	env := map[string]string{}
	for _, kv := range inspect.Config.Env {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	uses := map[string]bool{}
	for _, name := range target.Secrets {
		uses[strings.TrimSpace(name)] = true
	}
	mapped := map[string]bool{}
	var olds []string
	configured := map[string]bool{}
	files := map[string]bool{}
	for _, sec := range r.Config.Secrets {
		if !uses[sec.Name] {
			continue
		}
		if configured[sec.Name] {
			return refuse("secret %q is configured more than once", sec.Name)
		}
		configured[sec.Name] = true
		if len(sec.Mappings) == 0 {
			return refuse("secret %q has no mapping", sec.Name)
		}
		if inj := r.effectiveInject(sec); inj.Type == "file" {
			if inj.Path == "" || files[inj.Path] {
				return refuse("secret %q has no distinct file destination", sec.Name)
			}
			files[inj.Path] = true
			continue
		}
		for _, envName := range sec.Mappings {
			if envName == "" || mapped[envName] {
				return refuse("secret %q maps to an empty or already used environment variable %q", sec.Name, envName)
			}
			old, ok := env[envName]
			if !ok {
				return refuse("secret %q maps to %q, which the container does not define: it is consumed indirectly or was never delivered", sec.Name, envName)
			}
			mapped[envName] = true
			if old != "" {
				olds = append(olds, old)
			}
		}
	}
	for name := range uses {
		if !configured[name] {
			return refuse("secret %q has no configuration", name)
		}
	}
	derived := func(setting string) bool {
		for _, old := range olds {
			if setting == old || (len(old) >= minDerivedValueLen && strings.Contains(setting, old)) {
				return true
			}
		}
		return false
	}
	for k, v := range env {
		if !mapped[k] && derived(v) {
			return refuse("environment variable %q contains a rotated value", k)
		}
	}
	for k, v := range inspect.Config.Labels {
		if derived(v) {
			return refuse("label %q contains a rotated value", k)
		}
	}
	for _, arg := range append(append([]string{}, inspect.Config.Entrypoint...), inspect.Config.Cmd...) {
		if derived(arg) {
			return refuse("the container command contains a rotated value")
		}
	}
	return nil
}

// preservableVolumes requires every volume of the container to be declared in its host configuration. A
// volume the image declared implicitly would be replaced by an empty one.
func preservableVolumes(inspect container.InspectResponse) error {
	declared := map[string]bool{}
	for _, b := range inspect.HostConfig.Binds {
		if parts := strings.Split(b, ":"); len(parts) >= 2 {
			declared[parts[1]] = true
		}
	}
	for _, m := range inspect.HostConfig.Mounts {
		if m.Source != "" || m.Type != mount.TypeVolume {
			declared[m.Target] = true
		}
	}
	for _, m := range inspect.Mounts {
		if m.Type == mount.TypeVolume && !declared[m.Destination] {
			return fmt.Errorf("the anonymous volume at %q would not survive replacement", m.Destination)
		}
	}
	return nil
}

// ErrContainerChanged: the container is no longer the one that was inspected and authorized.
var ErrContainerChanged = errors.New("container changed since it was inspected")

// unchangedSince re-inspects a Compose container immediately before its first mutation and refuses if its
// identity, name, image, configuration, host configuration or mounts differ from the authorized snapshot.
// Other containers are not re-checked here.
func (r *ReloaderController) unchangedSince(ctx context.Context, target *TargetContainer, snapshot container.InspectResponse) error {
	if !isComposeTarget(target, snapshot) {
		return nil
	}
	current, err := r.cli.ContainerInspect(ctx, target.ID)
	if err != nil {
		return fmt.Errorf("%w: it cannot be inspected: %v", ErrContainerChanged, err)
	}
	if identityOf(current) != identityOf(snapshot) {
		return fmt.Errorf("%w: nothing was changed; the next rotation uses the new state", ErrContainerChanged)
	}
	return nil
}

func identityOf(in container.InspectResponse) string {
	if in.ContainerJSONBase == nil {
		return ""
	}
	b, err := json.Marshal([]any{in.ID, in.Name, in.Image, in.Config, in.HostConfig, in.Mounts})
	if err != nil {
		return ""
	}
	return string(b)
}
