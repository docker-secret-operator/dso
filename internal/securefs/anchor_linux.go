package securefs

import "golang.org/x/sys/unix"

// O_PATH lets the walk traverse search-only directories.
const dirWalkFlags = unix.O_PATH | unix.O_DIRECTORY | unix.O_NOFOLLOW | unix.O_CLOEXEC
