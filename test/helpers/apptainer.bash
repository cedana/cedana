#!/usr/bin/env bash

####################################
# Apptainer C/R test flows (SLURM) #
####################################
#
# Flows that test_slurm_job does not cover: a dump that must be refused, and a dump and
# restore after which the restored job must end with a given exit code.

# Prints the exit code (the part before ":") of job <id> once it has ended, or fails after
# <timeout> seconds.
apptainer_wait_job_exit_code() {
    local job_id="$1" timeout="${2:-180}" elapsed=0 state code
    while [ "$elapsed" -lt "$timeout" ]; do
        state=$(slurm_exec scontrol show job "$job_id" 2>/dev/null | grep -oP 'JobState=\K\S+' || true)
        case "$state" in
        COMPLETED | FAILED | CANCELLED | TIMEOUT | NODE_FAIL | OUT_OF_MEMORY)
            code=$(slurm_exec scontrol show job "$job_id" 2>/dev/null | grep -oP ' ExitCode=\K[0-9]+' | head -1)
            echo "${code:-}"
            return 0
            ;;
        esac
        sleep 2
        elapsed=$((elapsed + 2))
    done
    error_log "Job $job_id did not end in ${timeout}s"
    return 1
}

# Submits <sbatch>, checkpoints it after <wait> seconds, cancels it, restores it, and prints the
# ID of the restored job once it runs. The caller waits for the restored job.
apptainer_dump_and_restore() {
    local sbatch_file="$1" wait_s="${2:-10}"
    local job_id name action_id new_job_id="" c

    job_id=$(slurm_submit_script "$sbatch_file") || return 1
    wait_for_slurm_job_state "$job_id" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "$job_id" || return 1
    sleep "$wait_s"
    name="$(_get_slurm_job_name "$job_id")"
    action_id=$(checkpoint_slurm_job "$job_id") || return 1
    validate_action_id "$action_id" || return 1
    poll_slurm_action_status "$action_id" checkpoint 120 || return 1

    cancel_slurm_job "$job_id"
    sleep 2
    for c in $(_slurm_compute_containers); do
        docker exec "$c" bash -c '
            for mp in /usr/local/bin /usr/local/lib /usr/local/src /usr/lib/slurm; do
                mountpoint -q "$mp" 2>/dev/null && umount -l "$mp" 2>/dev/null
            done
            mount -a 2>/dev/null
        ' 2>/dev/null || true
    done

    restore_slurm_job "$action_id" "$SLURM_CLUSTER_ID" >/dev/null || return 1
    for _ in $(seq 1 30); do
        new_job_id=$(_detect_restored_job_id "$job_id" "$name")
        [ -n "$new_job_id" ] && [ "$new_job_id" != "$job_id" ] && break
        new_job_id=""
        sleep 2
    done
    [ -n "$new_job_id" ] || {
        error_log "No restored job for job $job_id"
        return 1
    }
    wait_for_slurm_job_state "$new_job_id" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "$job_id,$new_job_id" || return 1
    echo "$new_job_id"
}

# Submits <sbatch>, requests a checkpoint after <wait> seconds, and expects the checkpoint to
# fail while the job keeps running. Prints the job ID; the caller cancels the job.
# APPTAINER_PRE_DUMP_HOOK names a function that runs as "<fn> <job_id>" before the checkpoint.
# With <pattern>, the monitor of the job must log a line that has this text. The text tells
# which check refused the dump.
apptainer_expect_dump_refused() {
    local sbatch_file="$1" wait_s="${2:-10}" pattern="${3:-}"
    local job_id action_id state host lines=""

    job_id=$(slurm_submit_script "$sbatch_file") || return 1
    wait_for_slurm_job_state "$job_id" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "$job_id" || return 1
    sleep "$wait_s"
    if [ -n "${APPTAINER_PRE_DUMP_HOOK:-}" ]; then
        "$APPTAINER_PRE_DUMP_HOOK" "$job_id" || {
            cancel_slurm_job "$job_id"
            return 1
        }
    fi
    if action_id=$(checkpoint_slurm_job "$job_id") && validate_action_id "$action_id"; then
        if poll_slurm_action_status "$action_id" checkpoint 90; then
            error_log "The checkpoint of job $job_id succeeded, but it must be refused"
            cancel_slurm_job "$job_id"
            return 1
        fi
    fi
    state=$(slurm_exec scontrol show job "$job_id" 2>/dev/null | grep -oP 'JobState=\K\S+' || true)
    if [ "$state" != RUNNING ]; then
        error_log "Job $job_id is $state after the refused checkpoint, want RUNNING"
        _dump_job_failure_info "$job_id" "$SLURM_SCRIPT_WORKDIR" "$job_id"
        cancel_slurm_job "$job_id"
        return 1
    fi
    if [ -n "$pattern" ]; then
        host="$(_get_batch_host "$job_id")"
        for _ in $(seq 1 10); do
            lines=$(docker exec "$host" journalctl -t cedana-slurm-task-monitor --no-pager -o cat 2>/dev/null |
                grep -E "job(_id)?=${job_id}( |$)" || true)
            grep -qF -- "$pattern" <<<"$lines" && break
            sleep 1
        done
        if ! grep -qF -- "$pattern" <<<"$lines"; then
            error_log "The monitor of job $job_id on $host did not log '$pattern'. Its last lines:"
            error_log "$(tail -20 <<<"$lines")"
            cancel_slurm_job "$job_id"
            return 1
        fi
    fi
    echo "$job_id"
}

# Runs <cmd> on each compute node as the submit user; fails when it fails on one.
apptainer_on_nodes_as_user() {
    local c user_opts=()
    [ -n "${SLURM_SUBMIT_USER:-}" ] && user_opts=(-u "$SLURM_SUBMIT_USER")
    for c in $(_slurm_compute_containers); do
        docker exec "${user_opts[@]}" "$c" bash -c "$1" >/dev/null 2>&1 || return 1
    done
}

# Prints the image files named <glob> that are newer than <marker> on <host>, one per line.
apptainer_new_image_files() {
    local host="$1" marker="$2" glob="$3"
    docker exec "$host" bash -c 'find / -xdev \( -path /proc -o -path /sys \) -prune -o -type f -name "$2" -newer "$1" -print 2>/dev/null' _ "$marker" "$glob" || true
}
