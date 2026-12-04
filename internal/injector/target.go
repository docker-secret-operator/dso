package injector

import (
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/mount"
)

// DefaultDir is the tmpfs directory DSO mounts for file secrets.
const DefaultDir = "/run/secrets/dso"

var destinationName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// ValidateDestination rejects an unsafe directory or file name. The name must be a plain file name: nothing
// is silently reduced to its base name.
func ValidateDestination(dir, name string) error {
	if !path.IsAbs(dir) || path.Clean(dir) != dir || dir == "/" || strings.ContainsRune(dir, 0) {
		return fmt.Errorf("invalid --mount %q: must be an absolute, clean, non-root directory", dir)
	}
	if name == "." || name == ".." || !destinationName.MatchString(name) {
		return fmt.Errorf("invalid --secret %q: use a plain file name (letters, digits, '.', '_', '-'; no path separators)", name)
	}
	return nil
}

// CheckTarget refuses unless the container is running and dir lies inside
// a tmpfs mount declared in its configuration. The deepest declared mount that
// covers dir decides (a bind or volume nested under a tmpfs wins and refuses).
// The in-container /proc/mounts check in the injector remains the authority;
// this gate fails early and never lets a stopped container or an undeclared
// directory reach the exec.
func CheckTarget(in container.InspectResponse, dir string) error {
	if in.ContainerJSONBase == nil || in.State == nil {
		return fmt.Errorf("container state is unavailable")
	}
	if !in.State.Running || in.State.Paused || in.State.Restarting {
		return fmt.Errorf("container is not running (status %q); secrets are delivered only to a running container's tmpfs, never to the writable layer of a stopped one", in.State.Status)
	}
	best, bestTmpfs := -1, false
	consider := func(dest string, isTmpfs bool) {
		dest = path.Clean(dest)
		if dest == dir || dest == "/" || strings.HasPrefix(dir, dest+"/") {
			if len(dest) > best {
				best, bestTmpfs = len(dest), isTmpfs
			}
		}
	}
	if in.HostConfig != nil {
		for dest := range in.HostConfig.Tmpfs {
			consider(dest, true)
		}
	}
	for _, m := range in.Mounts {
		consider(m.Destination, m.Type == mount.TypeTmpfs)
	}
	if !bestTmpfs {
		return fmt.Errorf("%s is not inside a tmpfs mount of this container (found: %s); refusing to write plaintext to a persistent filesystem. Mount a tmpfs there (for example tmpfs: [%s] in the service definition) and recreate the container", dir, describeCover(best), DefaultDir)
	}
	return nil
}

func describeCover(best int) string {
	if best < 0 {
		return "no declared mount, so the container's writable layer"
	}
	return "a non-tmpfs mount"
}
