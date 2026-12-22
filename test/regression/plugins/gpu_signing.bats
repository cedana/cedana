#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
#
# bats file_tags=gpu,signing

load ../../helpers/utils
load ../../helpers/daemon
load ../../helpers/gpu

load_lib support
load_lib assert
load_lib file

# With signing on, the GPU controller hashes its dump files as it writes them and checks them
# as it reads them, and the daemon signs those hashes ("sha256.<name>") in place of the files
export CEDANA_CHECKPOINT_SIGNING=require

setup_file() {
    trap_gpu_signals
    if ! cmd_exists nvidia-smi; then
        skip "GPU not available"
    fi
    # Before the daemon starts: it signs with, and trusts, the keys in its environment
    KEYS=/tmp/cedana-keys-$(unix_nano)
    mkdir -p "$KEYS"
    cedana checkpoint keygen "$KEYS/signing"
    export KEYS
    export CEDANA_CHECKPOINT_SIGNING_KEY="$KEYS/signing"
    export CEDANA_CHECKPOINT_TRUSTED_KEYS="$KEYS/signing.pub"
    setup_file_daemon
}

setup() {
    trap_gpu_signals
    setup_daemon
}

teardown() {
    stop_other_daemon
    export CEDANA_ADDRESS="$SOCK" # for a test that pointed itself at the other daemon
    teardown_daemon
    check_gpu_signals
}

teardown_file() {
    teardown_file_daemon
    check_gpu_signals
    rm -rf "$KEYS"
}

# A file of GPU memory in a dump directory
gpu_mem_file() {
    find "$1" -name 'gpu-mem-*' ! -name 'sha256.*' -size +0 | sort | head -n 1
}

############
### Dump ###
############

# bats test_tags=dump
@test "[$GPU_INFO] dump GPU process signs the controller's file hashes (vector add)" {
    jid=$(unix_nano)
    name=$(unix_nano)

    cedana run process -g --jid "$jid" -- /cedana-samples/gpu_smr/vector_add
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid" --dir /tmp --name "$name" --compression none

    mem=$(gpu_mem_file "/tmp/$name")
    assert_exists "$mem"
    assert_exists "$(dirname "$mem")/sha256.$(basename "$mem")"

    # The controller's files too are left root's, for a restore to verify where they are
    run find "/tmp/$name" ! -user root
    assert_output ""

    # The daemon signed the controller's hashes of the file, in place of hashing it again
    run grep -c '"hashed_by"' "/tmp/$name/cedana-manifest.json"
    assert_success
    run grep '"gpu_files":"sha256:' "/tmp/$name/cedana-manifest.json"
    assert_success

    run cedana checkpoint verify "/tmp/$name"
    assert_success

    run cedana job kill "$jid"
    rm -rf "/tmp/$name"
}

###############
### Restore ###
###############

# bats test_tags=restore
@test "[$GPU_INFO] restore signed GPU process (vector add)" {
    jid=$(unix_nano)
    name=$(unix_nano)

    cedana run process -g --jid "$jid" -- /cedana-samples/gpu_smr/vector_add
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid" --dir /tmp --name "$name" --compression none

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "[$GPU_INFO] restore signed GPU process with dedup enabled (vector add)" {
    jid=$(unix_nano)
    name=$(unix_nano)

    start_other_daemon CEDANA_GPU_DEDUP_ENABLED=true
    export CEDANA_ADDRESS="$OTHER_SOCK"

    cedana run process -g --jid "$jid" -- /cedana-samples/gpu_smr/vector_add
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid" --dir /tmp --name "$name" --compression none

    assert [ -n "$(find "/tmp/$name" -name 'gpu-*dedup-manifest*')" ]
    run grep '"gpu_files":"sha256:' "/tmp/$name/cedana-manifest.json"
    assert_success

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "[$GPU_INFO] restore refuses a signed GPU checkpoint with a changed GPU file (vector add)" {
    jid=$(unix_nano)
    name=$(unix_nano)

    cedana run process -g --jid "$jid" -- /cedana-samples/gpu_smr/vector_add
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid" --dir /tmp --name "$name" --compression none

    mem=$(gpu_mem_file "/tmp/$name")
    assert_exists "$mem"
    flip_byte "$mem" $(($(stat -c %s "$mem") / 2))

    run cedana checkpoint verify "/tmp/$name"
    assert_failure
    assert_output --partial "was modified after it was signed"

    # The daemon does not read the file: the controller refuses it as it restores from it
    run cedana restore job "$jid"
    assert_failure

    run bats_pipe cedana ps \| grep "$jid"
    refute_output --partial "running"

    rm -rf "/tmp/$name"
}

# bats test_tags=restore
@test "[$GPU_INFO] restore with signing=warn restores a GPU checkpoint with a changed GPU file (vector add)" {
    jid=$(unix_nano)
    name=$(unix_nano)

    start_other_daemon CEDANA_CHECKPOINT_SIGNING=warn
    export CEDANA_ADDRESS="$OTHER_SOCK"

    cedana run process -g --jid "$jid" -- /cedana-samples/gpu_smr/vector_add
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid" --dir /tmp --name "$name" --compression none

    mem=$(gpu_mem_file "/tmp/$name")
    assert_exists "$mem"
    flip_byte "$mem" $(($(stat -c %s "$mem") / 2))

    # The restore goes on, with the file reported. What the process then does with the
    # changed memory is up to it.
    cedana restore job "$jid"

    run grep -rl "differs from its checkpoint" "/tmp/cedana-$(basename "$OTHER_SOCK")"
    assert_success

    run cedana job kill "$jid"
    rm -rf "/tmp/$name"
}
