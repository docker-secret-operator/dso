#!/bin/sh
# Isolated runner for synthetic security qualification, tests, fuzzing, mutation runs and project-executing
# tools. Private user, mount and network namespaces; empty tmpfs over every host DSO, credential and runtime
# path; private HOME/XDG/TMPDIR; minimal environment; no capabilities. ISO_ROOT=1 maps the caller to root
# inside that namespace only (not host root). Exit 125: the namespaces could not be set up.
# Usage: isotest.sh cmd args...
set -u
real_home=$HOME
GOCACHE=$(go env GOCACHE) GOMODCACHE=$(go env GOMODCACHE) GOPATH=$(go env GOPATH)
exec env -i PATH="$PATH" TERM=dumb LANG=C.UTF-8 REAL_HOME="$real_home" \
  GOCACHE="$GOCACHE" GOMODCACHE="$GOMODCACHE" GOPATH="$GOPATH" GOFLAGS=-mod=readonly GOPROXY="${ISO_GOPROXY:-off}" GOTOOLCHAIN="$(go env GOVERSION)" \
  unshare -U $([ "${ISO_ROOT:-}" = 1 ] && echo --map-root-user || echo --map-current-user) --keep-caps -m -n sh -c '
umask 022
ip link set lo up || exit 125
cwd=$(pwd)
# A private root directory owned by this user, so that path-ancestor ownership checks see a trusted "/".
mount -t tmpfs -o mode=0755,exec none /mnt || exit 125
R=/mnt
for d in usr etc data home var opt dev proc sys; do
  [ -d /$d ] || continue
  mkdir $R/$d && mount --rbind /$d $R/$d || exit 125
done
for l in bin sbin lib lib32 lib64 libx32; do [ -L /$l ] && ln -s "$(readlink /$l)" $R/$l; done
mkdir $R/tmp $R/run && mount -t tmpfs -o mode=0700,exec none $R/tmp && mount -t tmpfs -o mode=0755 none $R/run || exit 125
for d in /var/lib/dso /etc/dso "$REAL_HOME/.dso" "$REAL_HOME/.docker" "$REAL_HOME/.aws" "$REAL_HOME/.azure" "$REAL_HOME/.config" "$REAL_HOME/.kube" "$REAL_HOME/.ssh"; do
  if [ -d "$R$d" ]; then mount -t tmpfs -o mode=0700 none "$R$d" || exit 125; fi
done
# loopback names only: no resolver is reachable and the host table is not exposed
printf "127.0.0.1 localhost\n::1 localhost ip6-localhost\n" > $R/tmp/hosts && mount --bind $R/tmp/hosts $R/etc/hosts || exit 125
exec chroot $R sh -c '\''cd "$1" || exit 125; shift
mkdir -m 700 /tmp/home /tmp/xdg-config /tmp/xdg-data /tmp/xdg-cache /tmp/xdg-state /tmp/t || exit 125
export HOME=/tmp/home XDG_CONFIG_HOME=/tmp/xdg-config XDG_DATA_HOME=/tmp/xdg-data XDG_CACHE_HOME=/tmp/xdg-cache XDG_STATE_HOME=/tmp/xdg-state TMPDIR=/tmp/t DOCKER_HOST=unix:///tmp/no-docker.sock DOCKER_CONFIG=/tmp/home/.docker
exec setpriv --inh-caps=-all --ambient-caps=-all --bounding-set=-all -- "$@"'\'' sh "$cwd" "$@"' sh "$@"
