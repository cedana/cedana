#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
# bats file_tags=base,users

# What a user who isn't root may do with the daemon: everything with processes of their own, and nothing
# that they could not do themselves.

load ../helpers/utils
load ../helpers/daemon

load_lib support
load_lib assert
load_lib file

setup_file() {
    export BATS_NO_PARALLELIZE_WITHIN_FILE=true # the tests share the users, and end what runs as them
    export ALICE=cedana-alice-$$ BOB=cedana-bob-$$
    useradd -m "$ALICE"
    useradd -m "$BOB"
    setup_file_daemon
}

setup() {
    setup_daemon
    ALICE_HOME=$(getent passwd "$ALICE" | cut -d: -f6)
    ALICE_UID=$(id -u "$ALICE")
    JID=$(unix_nano)
    # Counts, in a file of its own that it keeps open and in its output
    cat >"$ALICE_HOME/count.sh" <<'EOF'
#!/bin/bash
exec 7>>count
for ((i = 1; ; i++)); do
    echo "$i" >&7
    echo "$i"
    sleep 0.2
done
EOF
    chmod 755 "$ALICE_HOME/count.sh"
    rm -f "$ALICE_HOME"/{count,secret,out}
}

teardown() {
    pkill -KILL -u "$ALICE" || true
    stop_other_daemon
    teardown_daemon
}

teardown_file() {
    teardown_file_daemon
    userdel -rf "$ALICE" || true
    userdel -rf "$BOB" || true
}

# Runs a command as the user, in their home: as <user> <command...>
as() {
    local user=$1
    shift
    (cd "$(getent passwd "$user" | cut -d: -f6)" &&
        setpriv --reuid "$user" --regid "$user" --init-groups --inh-caps=-all "$@")
}

counted() {
    tail -n 1 "$ALICE_HOME/count"
}

run_count() {
    as "$ALICE" cedana run process --jid "$JID" ./count.sh
    wait_for_file "$ALICE_HOME/count"
    sleep 1
}

dump_path() {
    as "$ALICE" cedana dump job "$JID" "$@" | awk '/Dumped to/ {print $NF}'
}

# bats test_tags=dump,restore
@test "users: run, dump and restore a process of one's own" {
    run_count
    pid=$(pid_for_jid "$JID")
    assert_equal "$(stat -c %U "/proc/$pid")" "$ALICE"

    path=$(dump_path)
    assert_equal "$(stat -c '%U %a' "$path")" "$ALICE 700"
    assert_equal "$(stat -c '%U %a' "$path.manifest.json")" "$ALICE 600"
    run as "$BOB" ls "$path"
    assert_failure
    dumped=$(counted)

    as "$ALICE" cedana restore job "$JID"
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
    assert_equal "$(awk -v n="$((dumped + 1))" 'NR == n' "$ALICE_HOME/count")" "$((dumped + 1))"
    pid=$(pid_for_jid "$JID")
    assert_equal "$(awk '/^Uid:/ {print $2, $3, $4, $5}' "/proc/$pid/status")" "$ALICE_UID $ALICE_UID $ALICE_UID $ALICE_UID"
    assert_equal "$(awk '/^Cap(Prm|Eff|Amb):/ {print $2}' "/proc/$pid/status" | sort -u)" 0000000000000000

    # As often as one likes
    path=$(dump_path)
    as "$ALICE" cedana restore job "$JID"

    as "$ALICE" cedana job kill "$JID"
    wait_for_no_pid "$(pid_for_jid "$JID")"
    as "$ALICE" cedana job delete "$JID"
    run as "$ALICE" cedana ps
    refute_output --partial "$JID"
}

# bats test_tags=dump,restore
@test "users: dump and restore a process, compressed" {
    as "$ALICE" setsid sh -c 'exec ./count.sh >out 2>&1 </dev/null' 3>&- 4>&- &
    wait_for_file "$ALICE_HOME/count"
    sleep 0.5
    path=$(as "$ALICE" cedana dump process "$(pgrep -o -u "$ALICE" count.sh)" --compression lz4 | awk '/Dumped to/ {print $NF}')
    assert_equal "$(stat -c '%U %a' "$path")" "$ALICE 600"
    assert_equal "$(stat -c '%U %a' "$path.manifest.json")" "$ALICE 600"
    dumped=$(counted)
    as "$ALICE" cedana restore process --path "$path"
    sleep 1
    [ "$(counted)" -gt "$dumped" ]
}

# bats test_tags=manage,dump,restore
@test "users: manage a process that one started" {
    as "$ALICE" setsid sh -c 'exec ./count.sh >out 2>&1 </dev/null' 3>&- 4>&- &
    wait_for_file "$ALICE_HOME/count"
    as "$ALICE" cedana manage process "$(pgrep -o -u "$ALICE" count.sh)" --jid "$JID"
    dump_path
    as "$ALICE" cedana restore job "$JID"

    run as "$ALICE" cedana manage process 1
    assert_failure
    assert_output --partial "belongs to another user"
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
    cat >"$ALICE_HOME/client.py" <<EOF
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
    as "$ALICE" cedana run process --jid "$JID" python3 client.py
    log=/var/log/cedana-output-$JID.log
    sleep 1
    assert_equal "$(tail -n 1 "$log")" sent
    dump_path
    as "$ALICE" cedana restore job "$JID"
    sleep 1
    assert_equal "$(tail -n 1 "$log")" closed
    kill "$server"
}

@test "users: others' jobs are not there" {
    run_count
    for cmd in "job inspect $JID" "job kill $JID" "job delete $JID" "job checkpoint list $JID" "dump job $JID" "restore job $JID" "job attach $JID"; do
        # shellcheck disable=SC2086
        run as "$BOB" cedana $cmd
        assert_failure
        assert_output --partial "not found"
    done
    run as "$BOB" cedana ps
    refute_output --partial "$JID"

    # Nor is a log that an earlier job of theirs left
    cedana job kill "$JID"
    wait_for_no_pid "$(pid_for_jid "$JID")"
    cedana job delete "$JID"
    as "$BOB" cedana run process --jid "$JID" sleep 60
    run as "$BOB" cat /var/log/cedana-output-"$JID".log
    assert_success
    assert_output ""
    cedana job kill "$JID"
    wait_for_no_pid "$(pid_for_jid "$JID")"
    cedana job delete "$JID"
    run_count

    # Root sees and does all
    run cedana ps
    assert_output --partial "$JID"
    cedana job kill "$JID"
}

# bats test_tags=dump
@test "users: only root can do what takes more than a user's rights" {
    refused() {
        run as "$ALICE" cedana "$@"
        assert_failure
        assert_output --partial "only root can"
    }
    refused run process --as-root id
    refused run process --gpu-enabled id
    refused daemon check

    run_count
    refused dump job "$JID" --dir "$ALICE_HOME"
    refused dump job "$JID" --name x
    refused dump job "$JID" --link-remap
    refused dump job "$JID" --external 'mnt[/]:x'
    refused restore job "$JID" --criu-opts '{"root": "/"}'
    refused restore process --path cedana://x

    # Nor have it write or read a file that they can't
    for flag in --out --pid-file; do
        as "$ALICE" cedana run process "$flag" /etc/cedana-test-"$JID" true || true
        assert_not_exists /etc/cedana-test-"$JID"
    done
    run as "$ALICE" cedana run process --jid "x/../../etc/$JID" true
    assert_failure

    run as "$ALICE" cedana dump process $$
    assert_failure
}

# A process with more rights than its user, which that user started, holds what the user may not see
# bats test_tags=dump
@test "users: a job with a process that has more rights isn't dumped" {
    install -o root -m 4755 "$(command -v sleep)" "$ALICE_HOME/setuid-sleep"
    as "$ALICE" cedana run process --jid "$JID" -- bash -c './setuid-sleep 600 & wait'
    sleep 1
    run as "$ALICE" cedana dump job "$JID"
    assert_failure
    assert_output --partial "belongs to another user"
    run cedana dump job "$JID" # what root takes of it would be the user's too
    assert_failure
    assert_output --partial "belongs to another user"
    run bash -c "ls -d /tmp/dump-process-$JID-*"
    assert_failure # nothing of it was kept
    pid_exists "$(pid_for_jid "$JID")"
    pkill -KILL setuid-sleep
}

# A restore opens the files that a process had open by their names, which its user can change
# bats test_tags=dump,restore
@test "users: a restore opens only what its user can" {
    run_count
    dump_path
    size=$(stat -c %s "$ALICE_HOME/count")
    head -c "$size" /dev/zero >"$BATS_TEST_TMPDIR/secret"
    install -o root -m "$(stat -c %a "$ALICE_HOME/count")" "$BATS_TEST_TMPDIR/secret" "/root/secret-$JID"
    ln -sf "/root/secret-$JID" "$ALICE_HOME/count"

    # Nor when root restores it: the checkpoint is its user's
    run as "$ALICE" cedana restore job "$JID"
    assert_failure
    assert_output --partial "Permission denied"
    run cedana restore job "$JID"
    assert_failure
    assert_output --partial "Permission denied"
    assert_equal "$(stat -c %s "/root/secret-$JID")" "$size"
    rm "/root/secret-$JID"
}

# bats test_tags=dump,restore
@test "users: root restores a user's checkpoint as that user" {
    run_count
    dump_path
    cedana restore job "$JID"
    sleep 0.5
    assert_equal "$(stat -c %U "/proc/$(pid_for_jid "$JID")")" "$ALICE"
}

@test "users: attach to a job of one's own" {
    run as "$ALICE" cedana run process --attach -- bash -c 'echo hello; exit 7'
    assert_equal "$status" 7
    assert_output --partial hello
}

@test "users: none where allow_users is off" {
    start_other_daemon CEDANA_ALLOW_USERS=false
    assert_equal "$(stat -c %a "$OTHER_SOCK")" 600
    run env CEDANA_ADDRESS="$OTHER_SOCK" setpriv --reuid "$ALICE" --regid "$ALICE" --init-groups cedana ps
    assert_failure
    CEDANA_ADDRESS="$OTHER_SOCK" cedana ps
}

@test "users: the daemon takes no database that a user made" {
    db=/tmp/cedana-test-$JID.db
    as "$ALICE" touch "$db"
    run env CEDANA_DB_PATH="$db" CEDANA_ADDRESS="$(random_sock)" CEDANA_CONFIG_DIR="$BATS_TEST_TMPDIR" cedana daemon start
    assert_failure
    assert_output --partial "database"
    rm -f "$db"
}
