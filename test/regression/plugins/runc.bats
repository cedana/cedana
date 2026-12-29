#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
# bats file_tags=runc

load ../../helpers/utils
load ../../helpers/daemon
load ../../helpers/runc

load_lib support
load_lib assert
load_lib file

setup_file() {
    setup_file_daemon
    do_once setup_rootfs
}

setup() {
    setup_daemon
}

teardown() {
    # A test's own overlay (OVERLAY_DIR, a tmpfs): its container and mounts go even if it failed
    if [ -n "${OVERLAY_DIR:-}" ]; then
        runc delete --force "$id" &>/dev/null || true
        umount -l "$OVERLAY_DIR"/rootfs &>/dev/null || true
        umount -l "$OVERLAY_DIR" &>/dev/null || true
        rm -rf "$OVERLAY_DIR"
    fi
    teardown_daemon
}

teardown_file() {
    teardown_file_daemon
}

###########
### Run ###
###########

@test "run container" {
    jid=$(unix_nano)
    log_file="/var/log/cedana-output-$jid.log"
    bundle="$(create_cmd_bundle "echo hello")"

    cedana run runc --bundle "$bundle" --jid "$jid"

    assert_exists "$log_file"
    assert_file_contains "$log_file" "hello"

    run cedana ps
    assert_success
    assert_output --partial "$jid"
}

# bats test_tags=serverless
@test "run container (without daemon)" {
    jid=$(unix_nano)
    bundle="$(create_cmd_bundle "echo hello")"

    run cedana run --no-server runc --bundle "$bundle" --jid "$jid"
    assert_success
    assert_output --partial "hello"
}

# bats test_tags=serverless
@test "run container (without daemon, exit code)" {
    jid=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "exit-code.sh" "$code")"

    run cedana run --no-server runc --bundle "$bundle" --jid "$jid"
    assert_equal $status $code
}

# bats test_tags=serverless
@test "run container (without daemon, detached)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    cedana run runc --no-server --bundle "$bundle" --detach --jid "$jid"

    sleep 1

    assert_equal "$(container_status "$jid")" "running"

    run runc kill "$jid" KILL
    run runc delete "$jid"
}

# bats test_tags=serverless
@test "run container (without daemon, PID file)" {
    jid=$(unix_nano)
    bundle="$(create_cmd_bundle "echo hello")"
    pid_file="/tmp/$jid.pid"

    run cedana run --no-server runc --bundle "$bundle" --jid "$jid" --pid-file "$pid_file"
    assert_success
    assert_output --partial "hello"

    assert_exists "$pid_file"
}

# bats test_tags=serverless
@test "run container (without daemon, signal forwarding)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh" 20)"
    pid_file="/tmp/$jid.pid"

    cedana run --no-server runc --bundle "$bundle" --jid "$jid" --pid-file "$pid_file" &
    cedana_pid=$!

    sleep 2 # so we don't "cancel" cedana run itself while it's still starting up the process

    wait_for_file "$pid_file" 5
    pid=$(cat "$pid_file")

    kill -TERM "$cedana_pid"
    wait_for_no_pid "$pid" 5
    status=0
    wait "$cedana_pid" || status=$? # not with run: a subshell can't wait for our child, and says 255 while it exits
    assert_equal $status 42
}

@test "run non-existent container" {
    jid=$(unix_nano)

    run cedana run runc --bundle "/non-existent" --jid "$jid"
    assert_failure

    run cedana ps
    assert_success
    refute_output --partial "$jid"
}

@test "run container with custom log" {
    jid=$(unix_nano)
    log_file="/tmp/$jid.log"
    bundle="$(create_cmd_bundle "echo hello")"

    cedana run runc --bundle "$bundle" --jid "$jid" --out "$log_file"

    assert_exists "$log_file"
    assert_file_contains "$log_file" "hello"
}

# bats test_tags=attach
@test "run container with attach" {
    jid=$(unix_nano)
    bundle="$(create_cmd_bundle "echo hello")"

    run cedana run runc --bundle "$bundle" --jid "$jid" --attach
    assert_success
    assert_output --partial "hello"
}

# bats test_tags=attach
@test "run container with attach (exit code)" {
    jid=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "exit-code.sh" "$code")"

    run cedana run runc --bundle "$bundle" --jid "$jid" --attach
    assert_equal $status $code
}

# bats test_tags=manage
@test "manage container (existing)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --detach --bundle "$bundle" "$id"

    sleep 1

    cedana manage runc "$id" --bundle "$bundle" --jid "$id"

    run cedana ps
    assert_success
    assert_output --partial "$id"

    run cedana job kill "$id"
}

# bats test_tags=manage
@test "manage container (upcoming)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    run cedana manage runc "$id" --bundle "$bundle" --jid "$id" --upcoming &

    sleep 2

    runc run --detach --bundle "$bundle" "$id"

    sleep 2

    run cedana ps
    assert_success
    assert_output --partial "$id"

    run cedana job kill "$id"
}

############
### Dump ###
############

# bats test_tags=dump
@test "dump container" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# Whoever has its UID on this machine has nothing to do with it
# bats test_tags=dump
@test "dump container (that runs as a user)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    chmod 755 "$(use_private_rootfs "$bundle")"
    jq '.process.user = {uid: 1000, gid: 1000}' "$bundle/config.json" >"$bundle/config.json.new"
    mv "$bundle/config.json.new" "$bundle/config.json"

    runc run --bundle "$bundle" "$id" --detach
    run cedana dump runc "$id"
    assert_success

    dump_file=$(awk '/Dumped to/ {print $NF}' <<<"$output")
    assert_equal "$(find "$dump_file" ! -user root)" ""

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (detached)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --bundle "$bundle" "$jid" --detach

    run cedana dump runc "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$jid" KILL
    run runc delete "$jid"
}

# bats test_tags=dump
@test "dump container (new job)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    cedana run runc --bundle "$bundle" --jid "$jid"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run cedana kill "$jid"
}

# bats test_tags=dump
@test "dump container (new job, attached)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    pid_file="/tmp/$(unix_nano).pid"

    cedana run runc --bundle "$bundle" --jid "$jid" --pid-file "$pid_file" --attach &

    wait_for_file "$pid_file"
    sleep 1

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run cedana kill "$jid"
}

# bats test_tags=dump,manage
@test "dump container (manage existing)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump,manage
@test "dump container (manage upcoming)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    # So that runc is seen setting it up, with a process of its own as the init
    jq '.hooks.createRuntime = [{path: "/bin/sleep", args: ["sleep", "0.6"]}]' "$bundle"/config.json >"$bundle"/config.json.tmp
    mv "$bundle"/config.json.tmp "$bundle"/config.json

    run cedana manage runc "$id" --jid "$jid" --bundle "$bundle" --upcoming &

    sleep 2

    runc run --detach --bundle "$bundle" "$id"

    sleep 2

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external NET namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "network" "/proc/1/ns/net"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external PID namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "pid" "/proc/1/ns/pid"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external IPC namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external UTS namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "uts" "/proc/1/ns/uts"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external CGROUP namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "cgroup" "/proc/1/ns/cgroup"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external ALL namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "network" "/proc/1/ns/net"
    share_namespace "$bundle" "pid" "/proc/1/ns/pid"
    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"
    share_namespace "$bundle" "uts" "/proc/1/ns/uts"
    share_namespace "$bundle" "cgroup" "/proc/1/ns/cgroup"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external binds mount)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir"
    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir2"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=dump
@test "dump container (external binds mount and namespaces)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir"
    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir2"
    share_namespace "$bundle" "network" "/proc/1/ns/net"
    share_namespace "$bundle" "pid" "/proc/1/ns/pid"
    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"
    share_namespace "$bundle" "uts" "/proc/1/ns/uts"
    share_namespace "$bundle" "cgroup" "/proc/1/ns/cgroup"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

###############
### Restore ###
###############

# bats test_tags=restore
@test "restore container" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# A mount whose source is gone, left at a bind mount's destination on the (shared) rootfs,
# e.g. the GPU shm mount of a container restored earlier, once its GPU controller exited,
# must not break restoring ("possibly malicious path detected"), and must be cleaned up
# bats test_tags=restore
@test "restore container (stale mount on rootfs)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    dest="/stale-mount-$id"
    bind_source=$(mktemp)
    add_bind_mount_to_bundle "$bundle" "$bind_source" "$dest"
    rootfs=$(use_private_rootfs "$bundle")

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    stale=$(mktemp)
    mount --bind "$stale" "$rootfs$dest"
    rm "$stale"
    run grep -F " $rootfs$dest " /proc/self/mountinfo
    assert_output --partial "//deleted" # as left in CI

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"

    run grep -F " $rootfs$dest " /proc/self/mountinfo
    refute_output --partial "//deleted"

    run runc delete --force "$id"
    run umount -l "$rootfs$dest" # whether anything is left is the next test's concern
    rm -f "$bind_source"
    rm -rf "$rootfs"
}

# Restoring must not leave mounts on the (shared) rootfs: once the container is gone and its
# bind source deleted (as the GPU shm file is, when its controller exits), they'd break every
# later restore there
# bats test_tags=restore
@test "restore container (no mount left on rootfs)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    dest="/leaked-mount-$id"
    bind_source=$(mktemp)
    add_bind_mount_to_bundle "$bundle" "$bind_source" "$dest"
    rootfs=$(use_private_rootfs "$bundle")

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"

    run runc delete --force "$id" # kills it, and waits for it to be gone
    rm -f "$bind_source"

    # Anywhere: the rootfs is also reachable through other mounts of it (e.g. CRIU's root)
    run grep -F "$dest " /proc/self/mountinfo
    assert_output ""
    rm -rf "$rootfs"
}

# A restore that fails after setting up its mounts must not leave them on the (shared) rootfs
# bats test_tags=restore
@test "restore container (failed, no mount left on rootfs)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    dest="/leaked-mount-$id"
    bind_source=$(mktemp)
    add_bind_mount_to_bundle "$bundle" "$bind_source" "$dest"
    rootfs=$(use_private_rootfs "$bundle")

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    # Without its memory pages, CRIU fails the restore after the mounts are set up
    run find "$dump_file" -name 'pages-*.img' -delete -print
    assert_output --partial "pages-"

    run cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"
    assert_failure

    run grep -F "$dest " /proc/self/mountinfo # anywhere, see above
    assert_output ""

    run runc delete --force "$id"
    rm -f "$bind_source"
    rm -rf "$rootfs"
}

# With rslave root propagation (as CRI sets for a HostToContainer volume) on a shared overlay
# rootfs (as the shim's is, under /run), the restored root is a slave of the rootfs, so
# unmounting what the restore mounted on the rootfs must not take the container's own
# mounts with it
# bats test_tags=restore
@test "restore container (rslave root propagation, keeps bind mounts)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    dir=$(mktemp -d)
    OVERLAY_DIR="$dir"
    # None of the overlay's dirs can be on overlay (e.g. the test container's root)
    mount -t tmpfs tmpfs "$dir"
    mount --make-shared "$dir" # as /run is, which the shim's rootfs is under
    mkdir "$dir"/lower "$dir"/upper "$dir"/work "$dir"/rootfs "$dir"/dir-source
    cp -a "$ROOTFS"/. "$dir"/lower
    mount -t overlay overlay -o lowerdir="$dir"/lower,upperdir="$dir"/upper,workdir="$dir"/work "$dir"/rootfs
    jq --arg root "$dir/rootfs" '.root.path = $root | .linux.rootfsPropagation = "rslave"' \
        "$bundle"/config.json >"$bundle"/config.json.tmp
    mv "$bundle"/config.json.tmp "$bundle"/config.json
    echo "file-$id" >"$dir"/file-source
    echo "dir-$id" >"$dir"/dir-source/marker
    add_bind_mount_to_bundle "$bundle" "$dir"/file-source "/bind-file"
    add_bind_mount_to_bundle "$bundle" "$dir"/dir-source "/bind-dir"

    # Detached, with no fd of bats' (which waits on them), so a failure never hangs the test
    runc run --detach --bundle "$bundle" "$id" </dev/null >/dev/null 2>&1

    sleep 2

    # Older runc (e.g. 1.3) leaves the root private, so there's nothing to propagate
    if ! grep -E '^\S+ \S+ \S+ / / .* master:' /proc/"$(runc state "$id" | jq -r .pid)"/mountinfo >/dev/null; then
        skip "$(runc --version | head -1) doesn't make the root a slave of the rootfs"
    fi

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc delete --force "$id"
    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"

    pid=$(runc state "$id" | jq -r .pid)
    run cat /proc/"$pid"/root/bind-file
    assert_output "file-$id"
    run cat /proc/"$pid"/root/bind-dir/marker
    assert_output "dir-$id"
}

# The RW layer goes into a fresh overlay's upperdir (as a new snapshot's), with the overlay
# unmounted for it: files written to a mounted overlay's upperdir may never show through it
# bats test_tags=restore,rwlayer
@test "restore container (RW layer into a fresh overlay)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    dir=$(mktemp -d)
    OVERLAY_DIR="$dir"
    # None of the overlay's dirs can be on overlay (e.g. the test container's root)
    mount -t tmpfs tmpfs "$dir"
    mkdir "$dir"/lower "$dir"/upper "$dir"/work "$dir"/rootfs
    cp -a "$ROOTFS"/. "$dir"/lower
    mount -t overlay overlay -o lowerdir="$dir"/lower,upperdir="$dir"/upper,workdir="$dir"/work "$dir"/rootfs
    jq --arg root "$dir/rootfs" '.root.path = $root' "$bundle"/config.json >"$bundle"/config.json.tmp
    mv "$bundle"/config.json.tmp "$bundle"/config.json

    runc run --detach --bundle "$bundle" "$id" </dev/null >/dev/null 2>&1
    sleep 1
    # A new file, and one that shadows the image's copy
    runc exec "$id" sh -c "echo new-$id >/rw-new && echo shadow-$id >/etc/hostname"

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc delete --force "$id"
    umount "$dir"/rootfs
    rm -rf "$dir"/upper "$dir"/work
    mkdir "$dir"/upper "$dir"/work
    mount -t overlay overlay -o lowerdir="$dir"/lower,upperdir="$dir"/upper,workdir="$dir"/work "$dir"/rootfs
    # Looked up through the overlay before the restore, so the overlay has the image's copy cached
    cat "$dir"/rootfs/etc/hostname >/dev/null

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle"

    pid=$(runc state "$id" | jq -r .pid)
    run cat /proc/"$pid"/root/rw-new
    assert_output "new-$id"
    run cat /proc/"$pid"/root/etc/hostname
    assert_output "shadow-$id"
    run cat "$dir"/rootfs/etc/hostname
    assert_output "shadow-$id"
}

# bats test_tags=restore
@test "restore container (PID file)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    pid_file="/tmp/$id.pidfile"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --pid-file "$pid_file"

    assert_exists "$pid_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore,serverless
@test "restore container (without daemon)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh" 3)"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore,serverless
@test "restore container (without daemon, exit code)" {
    id=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "date-loop.sh" 3 "$code")"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server
    assert_equal $status $code

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore,serverless
@test "restore container (without daemon, PID file)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh" 3)"
    pid_file="/tmp/$id.pidfile"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server --pid-file "$pid_file"

    assert_exists "$pid_file"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore,serverless
@test "restore container (without daemon, signal forwarding)" {
    id=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh" 20)"
    pid_file="/tmp/$id.pidfile"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server --pid-file "$pid_file" &
    cedana_pid=$!

    wait_for_file "$pid_file" 5
    pid=$(cat "$pid_file")

    sleep 2 # so we don't "cancel" cedana run itself while it's still starting up the process

    kill -TERM "$cedana_pid"
    wait_for_no_pid "$pid" 5
    status=0
    wait "$cedana_pid" || status=$? # not with run: a subshell can't wait for our child, and says 255 while it exits
    assert_equal $status 42
}

# bats test_tags=restore
@test "restore container (detached to attached)" {
    id=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "date-loop.sh" 3 "$code")"

    runc run --bundle "$bundle" "$id" --detach >/dev/null 2>&1 </dev/null

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc delete "$id"

    run cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --attach
    assert_equal $status $code

    status=$(container_status "$id")
    assert_equal "$status" "" # should be automatically deleted (as it was attached)
}

# bats test_tags=restore,serverless
@test "restore container (detached to without daemon)" {
    id=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "date-loop.sh" 3 "$code")"

    runc run --bundle "$bundle" "$id" --detach >/dev/null 2>&1 </dev/null

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc delete "$id"

    run cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server
    assert_equal $status $code

    status=$(container_status "$id")
    assert_equal "$status" "" # should be automatically deleted (as not detached & without daemon)
}

# bats test_tags=restore,serverless
@test "restore container (detached to without daemon detached)" {
    id=$(unix_nano)
    code=42
    bundle="$(create_workload_bundle "date-loop.sh" 3 "$code")"

    runc run --bundle "$bundle" "$id" --detach >/dev/null 2>&1 </dev/null

    run cedana dump runc "$id"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run runc delete "$id"

    cedana restore runc --id "$id" --path "$dump_file" --bundle "$bundle" --no-server --detach

    status=$(container_status "$id")
    assert_equal "$status" "running"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (new job)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    cedana run runc --bundle "$bundle" --jid "$jid"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run cedana kill "$jid"
}

# bats test_tags=restore
@test "restore container (new job, attached)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"
    pid_file="/tmp/$(unix_nano).pid"

    cedana run runc --bundle "$bundle" --jid "$jid" --pid-file "$pid_file" --attach &

    wait_for_file "$pid_file"
    sleep 1

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run cedana kill "$jid"
}

# bats test_tags=restore
@test "restore container (manage existing job)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external NET namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "network" "/proc/1/ns/net"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external PID namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "pid" "/proc/1/ns/pid"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external IPC namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external UTS namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "uts" "/proc/1/ns/uts"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external CGROUP namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "cgroup" "/proc/1/ns/cgroup"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    run cedana restore job "$jid"
    assert_failure
    assert_output --partial "CRIU does not support joining cgroup namespace"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external ALL namespace)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    share_namespace "$bundle" "network" "/proc/1/ns/net"
    share_namespace "$bundle" "pid" "/proc/1/ns/pid"
    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"
    share_namespace "$bundle" "uts" "/proc/1/ns/uts"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external bind mounts)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir"
    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir2"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (external bind mounts and namespaces)" {
    id=$(unix_nano)
    jid=$(unix_nano)
    bundle="$(create_workload_bundle "date-loop.sh")"

    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir"
    add_bind_mount "$bundle" "$(mktemp -d)" "/random/path/to/dir2"
    share_namespace "$bundle" "network" "/proc/1/ns/net"
    share_namespace "$bundle" "pid" "/proc/1/ns/pid"
    share_namespace "$bundle" "ipc" "/proc/1/ns/ipc"
    share_namespace "$bundle" "uts" "/proc/1/ns/uts"

    runc run --bundle "$bundle" "$id" &

    sleep 2

    cedana manage runc "$id" --jid "$jid" --bundle "$bundle"

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run runc kill "$id" KILL
    run runc delete "$id"
}

# bats test_tags=restore
@test "restore container (persistent mounts)" {
    jid=$(unix_nano)
    bundle="$(create_cmd_bundle "while true; do date > /persistent/date.txt; sleep 1; done")"

    add_env_var "$bundle" "CEDANA_PERSISTENT_MOUNTS" "/persistent"

    cedana run runc --bundle "$bundle" --jid "$jid"

    sleep 2

    run cedana dump job "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    cedana restore job "$jid"

    run cedana kill "$jid"
}
