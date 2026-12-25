#!/usr/bin/env bats

# bats file_tags=slurm,preemption

load ../helpers/utils
load ../helpers/slurm

##############################
# Preemption-Based C/R       #
##############################

# Runs the standalone scripts/test-preemption.sh shipped in cedana-slurm against
# the live cluster. Needs preemptible partitions (PREEMPT=1 at setup); the
# script's socket/monitor/log checks are node-local, so it runs on the compute
# node where the victim job lands.

# GPU workload the --gpu run uses, as seen inside the compute container.
SLURM_GPU_WORKLOAD="${SLURM_GPU_WORKLOAD:-/data/cedana-samples/gpu_smr/vector_add}"

# Stages the script on a compute node and sets COMPUTE + NODE_CPUS. Called
# directly, never in a subshell, so its skips take effect.
stage_preemption_script() {
    local script="${CEDANA_SLURM_DIR}/scripts/test-preemption.sh"
    [ -f "$script" ] || skip "test-preemption.sh not found at $script"

    COMPUTE="$(_slurm_compute_containers | awk '{print $1}')"
    [ -n "$COMPUTE" ] || skip "no compute container found"

    docker cp "$script" "${COMPUTE}:/tmp/test-preemption.sh"
    docker exec "$COMPUTE" chmod +x /tmp/test-preemption.sh

    # Preemptor demands the whole node to force eviction of the victim.
    NODE_CPUS="$(docker exec "$COMPUTE" sinfo -h -N -o '%c' 2>/dev/null | sort -n | tail -1)"
    [[ "$NODE_CPUS" =~ ^[0-9]+$ ]] || {
        error_log "could not read node CPU count from sinfo"
        return 1
    }

    # Submitting as the job user makes the job run as that user; its per-job monitor runs as root
    # (the default) or as that user (slurm.unprivileged: true). As root, both run as root.
    EXEC_USER=()
    if [ -n "${SLURM_SUBMIT_USER:-}" ]; then
        EXEC_USER=(-u "$SLURM_SUBMIT_USER")
    fi

    # docker exec sets HOME but leaves the cwd at /, and the script mktemps its
    # WORKDIR under $PWD, which the exec user cannot write to. Run from that
    # user's home instead -- the same place a user would run this from.
    local exec_home
    exec_home="$(docker exec "${EXEC_USER[@]}" "$COMPUTE" sh -c 'echo "$HOME"' | tr -d '\r')"
    [ -n "$exec_home" ] || exec_home=/var/tmp
    EXEC_WORKDIR=(-w "$exec_home")
}

# bats test_tags=dump,restore
@test "Preemption: Checkpoint/Restore on preempt" {
    [ "${PREEMPT:-0}" = "1" ] || skip "preemptible partitions not configured (PREEMPT=1)"

    stage_preemption_script

    run docker exec \
        -e LOW_PARTITION=debug \
        -e HIGH_PARTITION=high \
        -e PREEMPTOR_CPUS="$NODE_CPUS" \
        "${EXEC_USER[@]}" \
        "${EXEC_WORKDIR[@]}" \
        "$COMPUTE" /tmp/test-preemption.sh
    echo "$output"
    [ "$status" -eq 0 ]
}

# bats test_tags=dump,restore,gpu
@test "Preemption: Checkpoint/Restore on preempt (GPU)" {
    [ "${PREEMPT:-0}" = "1" ] || skip "preemptible partitions not configured (PREEMPT=1)"
    [ "${GPU:-0}" = "1" ] || skip "GPU tests disabled (GPU != 1)"

    stage_preemption_script

    docker exec "$COMPUTE" test -x "$SLURM_GPU_WORKLOAD" ||
        skip "GPU workload not found at $SLURM_GPU_WORKLOAD (samples not set up?)"

    run docker exec \
        -e LOW_PARTITION=debug \
        -e HIGH_PARTITION=high \
        -e PREEMPTOR_CPUS="$NODE_CPUS" \
        "${EXEC_USER[@]}" \
        "${EXEC_WORKDIR[@]}" \
        "$COMPUTE" /tmp/test-preemption.sh --gpu "$SLURM_GPU_WORKLOAD"
    echo "$output"
    [ "$status" -eq 0 ]
}

##############################
# Jobs without --signal      #
##############################

# --signal=B:USR1@N only opts a job into Slurm's warnings (time limit, preemption); an on-demand
# checkpoint works without it. counting.sbatch sets it, so these jobs run counting.sh from a
# script of their own.
_submit_without_signal() {
    local script="$BATS_TEST_TMPDIR/no-signal.sh"
    printf '#!/bin/bash\nbash cpu_smr/counting.sh\n' >"$script"
    SLURM_CEDANA_SIGNAL='' slurm_submit_script "$script"
}

teardown() {
    [ -z "${away:-}" ] || _spoke start
    cancel_slurm_job "${job:-}"
    cancel_slurm_job "${preemptor:-}"
}

# bats test_tags=dump,restore
@test "On demand: a job without --signal checkpoints, parks and resumes" {
    # Not local, so teardown can cancel it.
    job=$(_submit_without_signal)
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    # Its monitor has registered with the node's helper by the time it logs the wrapper's start
    _wait_monitor_logged "$job" 60 "attempt started" attempt=0

    slurm_submit_exec scancel -b -s USR1 "$job"
    _wait_monitor_logged "$job" 120 "attempt ended" attempt=0 held=true

    # Release once Slurm shows the hold; earlier, the release has nothing to release.
    for _ in $(seq 60); do
        slurm_exec squeue -h -j "$job" -o %r | grep -qi held && break
        sleep 2
    done
    slurm_submit_exec scontrol release "$job"
    # The release waits out Slurm's requeue delay (2 min by default).
    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=restore
    wait_for_slurm_job_state "$job" RUNNING 60
}

# bats test_tags=dump,restore
@test "Preemption: a job without --signal starts over and says how to opt in" {
    [ "${PREEMPT:-0}" = "1" ] || skip "preemptible partitions not configured (PREEMPT=1)"

    job=$(_submit_without_signal)
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    # Its monitor has registered with the node's helper by the time it logs the wrapper's start
    _wait_monitor_logged "$job" 60 "attempt started" attempt=0

    preemptor=$(slurm_submit_exec sbatch --parsable -p high --exclusive --wrap 'sleep 20' -o /dev/null |
        tail -1 | cut -d';' -f1 | tr -d '[:space:]')
    [ -n "$preemptor" ]

    # The partition's GraceTime, then Slurm's requeue delay (2 min by default).
    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=fresh
    if _monitor_logged "$job" "checkpoint completed" attempt=0; then
        error_log "job $job was checkpointed on preemption without --signal"
        return 1
    fi
    _job_output_has "$job" "if it was preempted, --signal=B:USR1@0 lets it be checkpointed first"
}

##############################
# With the spoke away        #
##############################

_spoke() { docker exec "$(slurm_spoke_container)" systemctl "$1" cedana-spoke; }

# Waits for the spoke to have an operation of $job of a kind that ended well, and prints it.
_job_operation_done() {
    local op deadline=$((SECONDS + 120))
    while [ "$SECONDS" -lt "$deadline" ]; do
        op="$(slurm_job_operations "$job" 2>/dev/null | jq -c --arg k "OPERATION_KIND_$1" 'select(.kind == $k and .state == "OPERATION_STATE_SUCCEEDED")')" || true
        [ -z "$op" ] || { echo "$op" && return 0; }
        sleep 3
    done
    error_log "the spoke has no $1 of job $job that ended well: $(slurm_job_operations "$job")"
    return 1
}

# Has a job preempted while the spoke is away: its node checkpoints it alone.
_preempt_alone() {
    [ "${PREEMPT:-0}" = "1" ] || skip "preemptible partitions not configured (PREEMPT=1)"
    [[ "$SLURM_SPOKE_STORAGE" == /* ]] || skip "the nodes reach cedana:// storage only through the spoke"

    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/cpu/counting.sbatch")
    wait_for_slurm_job_state "$job" RUNNING 90
    _wait_monitor_logged "$job" 60 "attempt started" attempt=0

    away=1
    _spoke stop
    preemptor=$(slurm_submit_exec sbatch --parsable -p high --exclusive --wrap 'sleep 20' -o /dev/null |
        tail -1 | cut -d';' -f1 | tr -d '[:space:]')
    [ -n "$preemptor" ]
    _wait_monitor_logged "$job" 120 "checkpoint completed" attempt=0
}

# bats test_tags=dump,restore
@test "Preemption: with the spoke away, a job is checkpointed and goes on, and the spoke hears of it later" {
    _preempt_alone
    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=restore
    wait_for_slurm_job_state "$job" RUNNING 60
    # Neither did the helper have to stay up for the spoke to hear of it
    docker exec "$(_get_batch_host "$job")" systemctl restart cedana-slurm

    _spoke start
    away=""
    wait_for_slurm_helpers
    local checkpoint restore
    checkpoint="$(_job_operation_done CHECKPOINT)"
    restore="$(_job_operation_done RESTORE)"
    jq -e '.trigger == "TRIGGER_PREEMPTION" and (.message | test("by itself")) and .owner != "" and .workloadName != ""' <<<"$checkpoint"
    [ "$(jq -r .checkpointId <<<"$checkpoint")" = "$(jq -r .checkpointId <<<"$restore")" ]
    # It is a checkpoint as any other: the spoke can start a new job from it
    local id copy
    id="$(jq -r .checkpointId <<<"$checkpoint")"
    slurm_spoke_api GET "/checkpoints/$id" | jq -e --arg j "$job" '.source.workload.id == $j and .source.workload.labels.partition != null'
    cancel_slurm_job "$job"
    copy="$(restore_slurm_checkpoint "$id" | jq -er .id)"
    wait_for_slurm_operation "$copy" 180
    job="$(slurm_operation "$copy" | jq -r '.workloadId // empty')" # for teardown
}

# bats test_tags=dump,restore
@test "Preemption: a job goes on from a checkpoint whose node never told the spoke of it" {
    _preempt_alone
    # As if the node were gone, with what it had to say
    local host
    host="$(slurm_exec squeue -h -j "$job" -o %B)"
    [[ "$host" == *[a-z]* ]] || host="$(_slurm_compute_containers | awk '{print $1}')"
    sleep 2
    docker exec "$host" bash -c 'systemctl stop cedana-slurm && rm -f /var/lib/cedana-slurm/*.report && systemctl start cedana-slurm'
    _spoke start
    away=""
    wait_for_slurm_helpers

    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=restore
    _job_operation_done RESTORE | jq -e '.message | test("by itself")'
}
