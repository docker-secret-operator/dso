//go:build unix && !linux

package securefs

import "golang.org/x/sys/unix"

// Without O_PATH every traversed directory must also be readable.
const dirWalkFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
