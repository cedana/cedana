#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
# bats file_tags=base,signing

load ../helpers/utils
load ../helpers/daemon

load_lib support
load_lib assert
load_lib file

export CEDANA_CHECKPOINT_SIGNING=require

setup_file() {
    # The daemon creates the key it signs with as it starts, and trusts the public key beside it
    KEYS=/tmp/cedana-keys-$(unix_nano)
    mkdir -p "$KEYS"
    export KEYS
    export CEDANA_CHECKPOINT_SIGNING_KEY="$KEYS/signing"
    export CEDANA_CHECKPOINT_TRUSTED_KEYS="$KEYS/signing.pub"
    setup_file_daemon
}

setup() {
    setup_daemon
}

teardown() {
    stop_other_daemon
    export CEDANA_ADDRESS="$SOCK" # for a test that pointed itself at the other daemon
    teardown_daemon
}

teardown_file() {
    teardown_file_daemon
    rm -rf "$KEYS"
}

############
### Keys ###
############

@test "daemon creates the signing key it is told of" {
    assert_equal "$(stat -c %a "$KEYS/signing")" 600
    assert_exists "$KEYS/signing.pub"

    # and keeps the one that is there
    key=$(cat "$KEYS/signing")
    start_other_daemon CEDANA_CHECKPOINT_SIGNING=require
    assert_equal "$(cat "$KEYS/signing")" "$key"
}

############
### Dump ###
############

# bats test_tags=dump
@test "dump signs the checkpoint" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    assert_exists "/tmp/$name/cedana-manifest.json"
    assert_exists "/tmp/$name/cedana-manifest.sig"

    run kill $pid
    rm -rf "/tmp/$name"
}

# bats test_tags=dump
@test "dump without a signing key leaves the checkpoint unsigned" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    start_other_daemon CEDANA_CHECKPOINT_SIGNING=off CEDANA_CHECKPOINT_SIGNING_KEY=

    CEDANA_ADDRESS="$OTHER_SOCK" cedana dump process $pid --name "$name" --dir /tmp --compression none

    assert_not_exists "/tmp/$name/cedana-manifest.sig"

    run kill $pid
    rm -rf "/tmp/$name"
}

###############
### Restore ###
###############

# bats test_tags=restore
@test "restore signed checkpoint" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    cedana restore process --path "/tmp/$name"

    run ps --pid $pid
    assert_success
    assert_output --partial "$pid"

    run kill $pid
    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore refuses a checkpoint with a changed file" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    pages=$(find "/tmp/$name" -name 'pages-*.img' | head -n 1)
    assert_exists "$pages"
    flip_byte "$pages" $(($(stat -c %s "$pages") / 2))

    run cedana restore process --path "/tmp/$name"
    assert_failure
    assert_output --partial "refusing to restore"
    assert_output --partial "was modified after it was signed"

    run ps --pid $pid
    assert_failure

    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore refuses a checkpoint with an added file" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    echo extra >"/tmp/$name/extra.img"

    run cedana restore process --path "/tmp/$name"
    assert_failure
    assert_output --partial "was added after it was signed"

    run ps --pid $pid
    assert_failure

    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore refuses a signed checkpoint that another user can change" {
    setpriv --reuid nobody --regid "$(id -g nobody)" --clear-groups sh -c 'while true; do date; sleep 1; done' &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    # A signed dump leaves the checkpoint root's, whoever the process ran as
    run find "/tmp/$name" ! -user root
    assert_output ""

    chown nobody "/tmp/$name"

    run cedana restore process --path "/tmp/$name"
    assert_failure
    assert_output --partial "is not a directory only root can change"

    run ps --pid $pid
    assert_failure

    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore refuses an unsigned checkpoint" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    start_other_daemon CEDANA_CHECKPOINT_SIGNING=off CEDANA_CHECKPOINT_SIGNING_KEY=

    CEDANA_ADDRESS="$OTHER_SOCK" cedana dump process $pid --name "$name" --dir /tmp --compression none

    run cedana restore process --path "/tmp/$name"
    assert_failure
    assert_output --partial "refusing to restore"

    run ps --pid $pid
    assert_failure

    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore refuses a checkpoint signed by a key that is not trusted" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    start_other_daemon CEDANA_CHECKPOINT_SIGNING_KEY="$KEYS/other" CEDANA_CHECKPOINT_TRUSTED_KEYS="$KEYS/other.pub"

    CEDANA_ADDRESS="$OTHER_SOCK" cedana dump process $pid --name "$name" --dir /tmp --compression none

    assert_exists "/tmp/$name/cedana-manifest.sig"

    run cedana restore process --path "/tmp/$name"
    assert_failure
    assert_output --partial "which is not trusted"

    run ps --pid $pid
    assert_failure

    # The same checkpoint, where its key is trusted
    CEDANA_ADDRESS="$OTHER_SOCK" cedana restore process --path "/tmp/$name"

    run ps --pid $pid
    assert_success

    run kill $pid
    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "restore with signing=warn restores a checkpoint that fails verification" {
    "$WORKLOADS"/date-loop.sh &
    pid=$!
    name=$(unix_nano)

    cedana dump process $pid --name "$name" --dir /tmp --compression none

    # A change that fails verification and leaves the process restorable
    echo extra >"/tmp/$name/extra.img"

    start_other_daemon CEDANA_CHECKPOINT_SIGNING=warn

    CEDANA_ADDRESS="$OTHER_SOCK" cedana restore process --path "/tmp/$name"

    run ps --pid $pid
    assert_success
    assert_output --partial "$pid"

    run grep "restoring anyway" "$(daemon_log_file "$OTHER_SOCK")"
    assert_success

    run kill $pid
    rm -rf "/tmp/$name"
}
