#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
#
# bats file_tags=gpu,users

# A user who isn't root and a GPU, without the daemon: the GPU controller is the user's too. See users.bats.

load ../../helpers/utils
load ../../helpers/daemon
load ../../helpers/gpu

load_lib support
load_lib assert

setup_file() {
    trap_gpu_signals
    if ! cmd_exists nvidia-smi; then
        skip "GPU not available"
    fi
    export BATS_NO_PARALLELIZE_WITHIN_FILE=true
    export CAROL=cedana-carol-$$
    useradd -m "$CAROL"
}

setup() {
    trap_gpu_signals
    DIR=$(mktemp -d /tmp/cedana-users-XXXXXX)
    chown "$CAROL" "$DIR"
}

teardown() {
    # The workload first: its GPU controller cleans up after it
    pkill -KILL -u "$CAROL" -f '^/cedana-samples/' || true
    for _ in $(seq 100); do
        pgrep -u "$CAROL" >/dev/null || break
        sleep 0.2
    done
    pkill -KILL -u "$CAROL" || true
    check_gpu_signals
}

teardown_file() {
    userdel -rf "$CAROL" || true
    check_gpu_signals
}

as_carol() {
    (cd "$DIR" && HOME=$(getent passwd "$CAROL" | cut -d: -f6) \
        setpriv --reuid "$CAROL" --regid "$CAROL" --init-groups --inh-caps=-all "$@")
}

# In the background, with its output in a file
start_as_carol() {
    local out=$1
    shift
    # shellcheck disable=SC2016
    as_carol setsid sh -c 'out=$1; shift; exec "$@" >"$out" 2>&1 </dev/null' _ "$out" "$@" 3>&- 4>&- &
}

# Until the workload has written a line more, or fail with what it wrote instead
goes_on() {
    local lines
    lines=$(grep -c Throughput "$DIR/$1" || true)
    for _ in $(seq 150); do
        [ "$(grep -c Throughput "$DIR/$1")" -gt "$lines" ] && return
        sleep 0.2
    done
    cat "$DIR/$1"
    return 1
}

# bats test_tags=dump,restore
@test "[$GPU_INFO] run, dump and restore a user's GPU process, without root" {
    start_as_carol run cedana run process --no-server -g -- /cedana-samples/gpu_smr/mem-throughput-saxpy-loop
    sleep 1
    goes_on run
    pid=$(pgrep -u "$CAROL" -f '^/cedana-samples/')
    controller=$(pgrep -o -u "$CAROL" -x cedana-gpu-cont)
    assert_equal "$(awk '/^CapPrm:/ {print $2}' "/proc/$controller/status")" 0000000000000000

    # At once after each other, though a restored process has the PID of the one before
    for n in 1 2 3; do
        run as_carol cedana dump process --no-server "$pid" --dir "$DIR"
        assert_success
        path=$(awk '/Dumped to/ {print $NF}' <<<"$output")
        assert [ -n "$(find "$path" -name 'gpu-*')" ]
        run pgrep -u "$CAROL" -x cedana-gpu-cont
        assert_output "" # it went with its process

        start_as_carol "restore$n" cedana restore process --no-server --path "$path"
        sleep 1
        goes_on "restore$n"
        assert_equal "$(pgrep -u "$CAROL" -f '^/cedana-samples/')" "$pid"
    done
}
