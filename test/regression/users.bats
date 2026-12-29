#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
# bats file_tags=base,users

# What a user who isn't root does with processes of their own: all of it with --no-server, as the daemon
# is root's. The kernel says what they may, and nothing here gives them more.

load ../helpers/utils
load ../helpers/daemon

load_lib support
load_lib assert
load_lib file

setup_file() {
    export BATS_NO_PARALLELIZE_WITHIN_FILE=true # the tests share the users, and end what runs as them
    export ALICE=cedana-alice-$$ BOB=cedana-bob-$$
    export CRIU=${CEDANA_PLUGINS_BIN_DIR:-/usr/local/bin}/criu # as installed: another may come first in PATH
    useradd -m "$ALICE"
    useradd -m "$BOB"
    setup_file_daemon
}

setup() {
    setup_daemon
    JID=$(unix_nano)
    # Of the test alone, so that nothing of another one is in it
    DIR=$(mktemp -d /tmp/cedana-users-XXXXXX)
    mkdir "$DIR/checkpoints"
    chown "$ALICE" "$DIR" "$DIR/checkpoints"
    chmod 755 "$DIR"
    # Counts, in a file of its own that it keeps open and in its output, beside a child with threads
    cat >"$DIR/count.sh" <<'EOF'
#!/bin/bash
exec 7>>count
python3 -c 'import threading, time; [threading.Thread(target=time.sleep, args=(600,)).start() for _ in range(3)]' &
for ((i = 1; ; i++)); do
    echo "$i" >&7
    echo "$i"
    sleep 0.2
done
EOF
    chmod 755 "$DIR/count.sh"
}

teardown() {
    pkill -KILL -u "$ALICE" || true
    pkill -KILL -u "$BOB" || true
    pkill -KILL setuid-sleep || true # as root
    teardown_daemon
}

teardown_file() {
    teardown_file_daemon
    userdel -rf "$ALICE" || true
    userdel -rf "$BOB" || true
}

# Runs a command as the user: as <user> <command...>
as() {
    local user=$1
    shift
    (cd "$DIR" && HOME=$(getent passwd "$user" | cut -d: -f6) \
        setpriv --reuid "$user" --regid "$user" --init-groups --inh-caps=-all "$@")
}

# Starts a command as the user in the background, with its output in the file "out"
start_as() {
    local user=$1
    shift
    install -o "$user" /dev/null "$DIR/out"
    # shellcheck disable=SC2016
    as "$user" setsid sh -c 'exec "$@" >out 2>&1 </dev/null' _ "$@" 3>&- 4>&- &
}

counted() {
    tail -n 1 "$DIR/count"
}

start_count() {
    start_as "$ALICE" "$@" ./count.sh
    wait_for_file "$DIR/count"
    sleep 1
    pid=$(pgrep -o -u "$ALICE" -x count.sh)
}

# Sets path to the checkpoint
dump() {
    run as "$ALICE" cedana dump process --no-server "$pid" "$@"
    assert_success
    path=$(awk '/Dumped to/ {print $NF}' <<<"$output")
}

# In the background, as the restored process is the command's until it exits
restore() {
    start_as "$ALICE" cedana restore process --no-server --path "$path"
    for _ in $(seq 50); do
        pid_exists "$pid" && return
        sleep 0.2
    done
    cat "$DIR/out"
    return 1
}

# bats test_tags=dump,restore
@test "users: run, dump and restore a process of one's own, without root" {
    start_count cedana run process --no-server
    assert_equal "$(stat -c %U "/proc/$pid")" "$ALICE"

    # As often as one likes
    for _ in 1 2 3; do
        dump
        assert_equal "$(stat -c '%U %a' "$path")" "$ALICE 700"
        assert_equal "$(stat -c '%U %a' "$path.manifest.json")" "$ALICE 600"
        run as "$BOB" ls "$path"
        assert_failure
        run pid_exists "$pid"
        assert_failure
        dumped=$(counted)

        restore
        sleep 1
        [ "$(counted)" -gt "$dumped" ]
        assert_equal "$(awk -v n="$((dumped + 1))" 'NR == n' "$DIR/count")" "$((dumped + 1))"
        assert_equal "$(awk '/^Uid:/ {print $2, $3, $4, $5}' "/proc/$pid/status")" "$(id -u "$ALICE" | awk '{print $1, $1, $1, $1}')"
        assert_equal "$(awk '/^Cap(Prm|Eff|Amb):/ {print $2}' "/proc/$pid/status" | sort -u)" 0000000000000000
    done
}

# bats test_tags=dump,restore
@test "users: dump a process that cedana did not start, compressed" {
    start_count env
    dump --dir "$DIR/checkpoints" --compression lz4
    assert_equal "$(stat -c '%U %a' "$path")" "$ALICE 600"
    dumped=$(counted)
    restore
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
}

# bats test_tags=dump
@test "users: a process that is dumped goes on, if asked" {
    start_count cedana run process --no-server
    dump --leave-running
    dumped=$(counted)
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
}

# bats test_tags=dump,restore
@test "users: open TCP connections are closed after a restore" {
    port=$(random_free_port)
    python3 -c "
import socket, time
s = socket.create_server(('127.0.0.1', $port)); c, _ = s.accept()
while c.recv(10): pass
time.sleep(600)" 3>&- &
    server=$!
    cat >"$DIR/client.py" <<EOF
import socket, time
s = socket.create_connection(("127.0.0.1", $port))
while True:
    try:
        s.sendall(b"x"); print("sent", flush=True)
    except OSError:
        print("closed", flush=True)
    time.sleep(0.2)
EOF
    sleep 0.5
    start_as "$ALICE" python3 client.py
    sleep 1
    pid=$(pgrep -u "$ALICE" -f client.py)
    assert_equal "$(tail -n 1 "$DIR/out")" sent
    dump
    restore
    sleep 1
    assert_equal "$(tail -n 1 "$DIR/out")" closed
    kill "$server"
}

@test "users: the daemon is for root only" {
    assert_equal "$(stat -c '%U %a' "$CEDANA_ADDRESS")" "root 600"
    for cmd in ps "run process true" "dump process $$" "restore process --path /tmp"; do
        # shellcheck disable=SC2086
        run as "$ALICE" cedana $cmd
        assert_failure
        assert_output --partial "the daemon is for root only"
        assert_output --partial "--no-server"
    done
}

# criu could trace any process, whoever runs it
# bats test_tags=dump
@test "users: only processes that are all one's own are dumped" {
    as "$ALICE" mkdir "$DIR/images"
    refused() {
        run as "$ALICE" cedana dump process --no-server "$1" --dir "$DIR/checkpoints"
        assert_failure
        assert_output --partial "ermission denied"
        run as "$ALICE" "$CRIU" dump --unprivileged --tree "$1" --images-dir "$DIR/images" --leave-running
        assert_failure
        assert_output --partial "only root may dump it"
        run find "$DIR" -name 'pages*'
        assert_output ""
        pid_exists "$1"
    }

    start_as "$BOB" sleep 600
    sleep 0.5
    refused "$(pgrep -u "$BOB" -x sleep)"

    sleep 600 3>&- &
    refused $!
    kill $!

    # Nor one's own that has another with more rights
    install -o root -m 4755 "$(command -v sleep)" "$DIR/setuid-sleep"
    start_as "$ALICE" bash -c './setuid-sleep 600 & wait'
    sleep 1
    refused "$(pgrep -u "$ALICE" -x bash)"
    pid_exists "$(pgrep -x setuid-sleep)"
    pkill -KILL setuid-sleep

    # Nor one that runs what its user can't read
    install -o root -m 711 "$(command -v sleep)" "$DIR/secret-sleep"
    start_as "$ALICE" ./secret-sleep 600
    sleep 0.5
    refused "$(pgrep -u "$ALICE" -x secret-sleep)"
}

# bats test_tags=dump
@test "users: criu runs no code of theirs with its capabilities" {
    cat >"$BATS_TEST_TMPDIR/code.c" <<'EOF'
#include <stdio.h>
__attribute__((constructor)) static void run(void) { fprintf(stderr, "CODE RAN\n"); }
EOF
    as "$ALICE" mkdir "$DIR/lib" "$DIR/images"
    gcc -shared -fPIC -o "$DIR/lib/code.so" "$BATS_TEST_TMPDIR/code.c"
    printf '#!/bin/sh\ngrep CapEff /proc/self/status >>%s\n' "$DIR/caps" >"$DIR/action.sh"
    chmod 755 "$DIR/action.sh" "$DIR/lib/code.so"

    start_as "$ALICE" sleep 600
    sleep 0.5
    criu=("$CRIU" dump --unprivileged --tree "$(pgrep -u "$ALICE" -x sleep)" --images-dir "$DIR/images" --leave-running)
    for with in "CRIU_LIBS_DIR=$DIR/lib" "LD_PRELOAD=$DIR/lib/code.so"; do
        run as "$ALICE" sh -c "$with ${criu[*]}"
        assert_success
        refute_output --partial "CODE RAN"
    done
    run as "$ALICE" "${criu[@]}" --libdir "$DIR/lib"
    assert_success
    refute_output --partial "CODE RAN"
    run as "$ALICE" "${criu[@]}" --action-script "$DIR/action.sh"
    assert_equal "$(sort -u "$DIR/caps")" "$(printf 'CapEff:\t0000000000000000')"
}

# bats test_tags=dump,restore,manage
@test "users: root dumps a user's process, and restores it as that user" {
    start_count env
    cedana manage process "$pid" --jid "$JID"
    run cedana dump job "$JID"
    assert_success
    path=$(awk '/Dumped to/ {print $NF}' <<<"$output")
    assert_equal "$(stat -c '%U %a' "$path")" "$ALICE 700"
    dumped=$(counted)
    cedana restore job "$JID"
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
    assert_equal "$(stat -c %U "/proc/$(pid_for_jid "$JID")")" "$ALICE"
    cedana job kill "$JID"
}

# bats test_tags=dump,restore
@test "users: root does so without the daemon too, compressed" {
    start_count env
    run cedana dump process --no-server "$pid" --dir "$DIR/checkpoints" --compression lz4
    assert_success
    path=$(awk '/Dumped to/ {print $NF}' <<<"$output")
    assert_equal "$(stat -c '%U %a' "$path" "$path.manifest.json")" "$ALICE 600"$'\n'"$ALICE 600"
    dumped=$(counted)
    (cd "$DIR" && exec cedana restore process --no-server --path "${path#"$DIR/"}" --pid-file "$BATS_TEST_TMPDIR/pid") >/dev/null 2>&1 </dev/null 3>&- &
    restoring=$!
    wait_for_file "$BATS_TEST_TMPDIR/pid"
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
    assert_equal "$(cat "$BATS_TEST_TMPDIR/pid")" "$pid"
    assert_equal "$(stat -c %U "/proc/$pid")" "$ALICE"
    kill "$restoring" # it passes signals on to the process
    wait "$restoring" || true
    run pid_exists "$pid"
    assert_failure
}

# What root takes of it would be the user's to read
# bats test_tags=dump,manage
@test "users: root dumps no process of a user's that has more rights" {
    refused() {
        cedana manage process "$1" --jid "$JID-$1"
        for what in "job $JID-$1" "process $1"; do
            # shellcheck disable=SC2086
            run cedana dump $what
            assert_failure
            assert_output --partial "is not all its user's"
        done
        run bash -c "ls -d /tmp/dump-process-$JID-$1-*"
        assert_failure # nothing of it was kept
        pid_exists "$1"
    }

    install -o root -m 4755 "$(command -v sleep)" "$DIR/setuid-sleep"
    start_as "$ALICE" bash -c './setuid-sleep 600 & wait'
    sleep 1
    refused "$(pgrep -u "$ALICE" -x bash)"
    pkill -KILL setuid-sleep

    # Nor one that runs what its user can't read
    install -o root -m 711 "$(command -v sleep)" "$DIR/secret-sleep"
    start_as "$ALICE" ./secret-sleep 600
    sleep 0.5
    refused "$(pgrep -u "$ALICE" -x secret-sleep)"
}

# A restore opens the files that a process had open by their names, which its user can change
# bats test_tags=dump,restore,manage
@test "users: a restore by root opens only what the process's user can" {
    start_count env
    cedana manage process "$pid" --jid "$JID"
    cedana dump job "$JID"
    size=$(stat -c %s "$DIR/count")
    head -c "$size" /dev/zero >"$BATS_TEST_TMPDIR/secret"
    install -o root -m "$(stat -c %a "$DIR/count")" "$BATS_TEST_TMPDIR/secret" "/root/secret-$JID"
    ln -sf "/root/secret-$JID" "$DIR/count"

    path=$(find /tmp -maxdepth 1 -name "dump-process-$JID-*" -type d)
    for how in "job $JID" "process --no-server --path $path"; do
        # shellcheck disable=SC2086
        run timeout 60 cedana restore $how
        assert_failure
        assert_output --partial "Permission denied"
    done
    assert_equal "$(stat -c %s "/root/secret-$JID")" "$size"
    rm "/root/secret-$JID"
}

@test "users: the daemon takes no database that a user made" {
    db=/tmp/cedana-test-$JID.db
    as "$ALICE" touch "$db"
    run env CEDANA_DB_PATH="$db" CEDANA_ADDRESS="$(random_sock)" CEDANA_CONFIG_DIR="$BATS_TEST_TMPDIR" cedana daemon start
    assert_failure
    assert_output --partial "database"
    rm -f "$db"
}
