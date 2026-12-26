#!/usr/bin/env bats

# bats file_tags=slurm,unprivileged,cosched

load ../helpers/utils
load ../helpers/slurm
load ../helpers/slurm_setup

#############################
# Multi-user co-scheduling  #
#############################

# SLURM shares a node between users by default (ExclusiveUser=NO), so two users'
# cedana jobs routinely run side by side. Each gets its own monitor, socket and
# checkpoint; anything they share on the node (sockets under /tmp/cedana, the
# log) has to tolerate that.

# A different name each run, so a test that only works for one hardcoded user
# fails somewhere rather than everywhere.
COSCHED_NAMES=(brandon yash will neel james)
_cosched_idx=$((RANDOM % ${#COSCHED_NAMES[@]}))
SECOND_USER="${SLURM_SECOND_USER:-${COSCHED_NAMES[$_cosched_idx]}}"
SECOND_UID="${SLURM_SECOND_UID:-$((2001 + _cosched_idx))}"
COSCHED_SAMPLE="${COSCHED_SAMPLE:-cpu/counting.sbatch}"

# Submits a long-running sample as $1. Unlike slurm_submit_job this caps memory:
# with --mem=0 a job reserves the whole node and the second user's job queues
# behind it instead of co-scheduling, which would make this test vacuous.
_cosched_submit() {
    local user="$1" out
    out=$(SLURM_SUBMIT_USER="$user" slurm_submit_exec bash -c \
        "cd /data/cedana-samples/slurm/$(dirname "$COSCHED_SAMPLE") && \
         sbatch --parsable --overcommit --export=ALL --cedana --signal=B:USR1@0 \
         --cpus-per-task=1 --mem=256M '$(basename "$COSCHED_SAMPLE")'" 2>&1) || {
        error_log "sbatch as $user failed: $out"
        return 1
    }
    echo "$out" | tail -1 | cut -d';' -f1 | tr -d '[:space:]'
}

# Runs after every attempt, so a failed attempt's jobs do not hold the node and
# leave a retry's jobs pending.
teardown() {
    cancel_slurm_job "${job_a:-}"
    cancel_slurm_job "${job_b:-}"
}

# bats test_tags=dump,samples
@test "Co-scheduling: two users' jobs checkpoint on the same node" {
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"

    SLURM_SUBMIT_USER="$SECOND_USER" SLURM_SUBMIT_UID="$SECOND_UID" \
        setup_slurm_unprivileged_user

    # Not local, so teardown can cancel them.
    job_a=$(_cosched_submit "$SLURM_SUBMIT_USER")
    job_b=$(_cosched_submit "$SECOND_USER")
    [ -n "$job_a" ] && [ -n "$job_b" ]

    wait_for_slurm_job_state "$job_a" RUNNING 90
    wait_for_slurm_job_state "$job_b" RUNNING 90

    # Assert they really do share a node -- if the scheduler serialised them the
    # rest of the test would pass while proving nothing.
    local host_a host_b
    host_a=$(_get_batch_host "$job_a")
    host_b=$(_get_batch_host "$job_b")
    info_log "job $job_a on '$host_a', job $job_b on '$host_b'"
    [ -n "$host_a" ]
    [ "$host_a" = "$host_b" ]

    # The spoke takes a checkpoint of a job once its monitor has registered with the node's helper,
    # a moment after the job starts: checkpoint_slurm_job retries until then.
    local op_a op_b
    op_a=$(checkpoint_slurm_job "$job_a")
    op_b=$(checkpoint_slurm_job "$job_b")

    wait_for_slurm_operation "$op_a" 180
    wait_for_slurm_operation "$op_b" 180
}
