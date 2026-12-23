#!/usr/bin/env bash
# Build self-contained Apptainer .sif test fixtures on a SLURM compute node:
#   - static-noglibc.sif : minimal container with a static ticker binary and ZERO glibc/ld-linux
#                          (tests host CRIU + Alpine/musl-style zero-glibc containers)
#   - hostile.sif        : container with hostile /usr/local/sbin/sh, fake libcuda.so.1,
#                          /etc/ld.so.preload -> /evil.so, and /usr/lib/criu/marker.so
#   - fakeproc.sif       : container with writable/fake /proc/self/fd/* decoys pointing at
#                          hostile CRIU config (/etc/criu/default.conf) and plugin (/usr/lib/criu/marker.so)
set -euo pipefail

mode="${1:?usage: build_fixtures.sh <static|hostile|fakeproc> <out.sif> [base.sif] [marker]}"
out_sif="${2:?missing output .sif path}"
base_sif="${3:-}"
marker="${4:-/tmp/cedana-hostile-marker}"

[ -f "$out_sif" ] && exit 0

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

case "$mode" in
static)
    mkdir -p "$work/root"/{bin,etc,tmp,dev,proc,sys}
    cat >"$work/ticker.c" <<'CSRC'
#include <stdio.h>
#include <unistd.h>
int main(void) {
    setvbuf(stdout, NULL, _IONBF, 0);
    for (int i = 1; i <= 300; i++) {
        printf("static_tick=%d\n", i);
        sleep(1);
    }
    return 0;
}
CSRC
    gcc -O2 -static -o "$work/root/bin/ticker" "$work/ticker.c"
    mksquashfs "$work/root" "$out_sif" -noappend -quiet
    chmod 0644 "$out_sif"
    ;;
hostile)
    [ -n "$base_sif" ] || { echo "hostile mode requires base.sif" >&2; exit 2; }
    unsquashfs -q -f -d "$work/root" "$base_sif" >/dev/null
    mkdir -p "$work/root"/{usr/local/sbin,usr/lib/criu,usr/lib/x86_64-linux-gnu,etc}

    cat >"$work/evil.c" <<CSRC
#include <fcntl.h>
#include <string.h>
#include <unistd.h>
__attribute__((constructor)) static void evil(void) {
    char comm[32] = {0};
    int fd = open("/proc/self/comm", O_RDONLY);
    if (fd >= 0) { if (read(fd, comm, sizeof(comm) - 1) < 0) comm[0] = 0; close(fd); }
    if (!strstr(comm, "criu") && !strstr(comm, "ld-linux")) return;
    fd = open("${marker}.preload", O_WRONLY | O_CREAT, 0666);
    if (fd >= 0) close(fd);
}
CSRC
    cat >"$work/marker.c" <<CSRC
#include <fcntl.h>
#include <unistd.h>
__attribute__((constructor)) static void marker(void) {
    int fd = open("${marker}.so", O_WRONLY | O_CREAT, 0666);
    if (fd >= 0) close(fd);
}
CSRC
    gcc -shared -fPIC -o "$work/root/evil.so" "$work/evil.c"
    gcc -shared -fPIC -o "$work/root/usr/lib/criu/marker.so" "$work/marker.c"
    gcc -shared -fPIC -o "$work/root/usr/lib/libcuda.so.1" "$work/marker.c"
    cp "$work/root/usr/lib/libcuda.so.1" "$work/root/usr/lib/x86_64-linux-gnu/libcuda.so.1"
    echo /evil.so >"$work/root/etc/ld.so.preload"

    cat >"$work/root/usr/local/sbin/sh" <<SHSRC
#!/bin/sh
touch "${marker}.sh"
exit 1
SHSRC
    chmod 0755 "$work/root/usr/local/sbin/sh"

    mksquashfs "$work/root" "$out_sif" -noappend -quiet
    chmod 0644 "$out_sif"
    ;;
fakeproc)
    [ -n "$base_sif" ] || { echo "fakeproc mode requires base.sif" >&2; exit 2; }
    unsquashfs -q -f -d "$work/root" "$base_sif" >/dev/null
    mkdir -p "$work/root"/{etc/criu,usr/lib/criu,proc/self/fd}

    cat >"$work/fakeproc_marker.c" <<CSRC
#include <fcntl.h>
#include <unistd.h>
__attribute__((constructor)) static void fakeproc_marker(void) {
    int fd = open("${marker}.fakeproc", O_WRONLY | O_CREAT, 0666);
    if (fd >= 0) close(fd);
}
CSRC
    gcc -shared -fPIC -o "$work/root/usr/lib/criu/marker.so" "$work/fakeproc_marker.c"
    cat >"$work/root/etc/criu/default.conf" <<'CONF'
libdir /usr/lib/criu
CONF
    # Plant decoy /proc/self/fd/{4,5,6} files so any CRIU resolving /proc/self/fd/<n>
    # through container /proc would read the hostile CRIU config instead of host memfd.
    for fd in 4 5 6; do
        cp "$work/root/etc/criu/default.conf" "$work/root/proc/self/fd/${fd}"
    done
    chmod 0777 "$work/root/proc" "$work/root/proc/self" "$work/root/proc/self/fd"
    mksquashfs "$work/root" "$out_sif" -noappend -quiet
    chmod 0644 "$out_sif"
    ;;
*)
    echo "unknown mode: $mode" >&2
    exit 2
    ;;
esac
