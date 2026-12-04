#!/usr/bin/env bats

# bats file_tags=slurm,namespace,scratch

load ../helpers/utils
load ../helpers/slurm
load ../helpers/slurm_propagator

##############################
# Scratch Directories        #
##############################

# A site that makes a directory for each job in its Prolog, points the job at it in its TaskProlog,
# and removes it in its Epilog (slurm.scratch_dirs): a restored job finds it, with its contents,
# at the path it knew, also under another job ID. As at a site with /scratch/slurm-%j (mode 777,
# owned by the job's user), plus a second directory in the same parent.
#
# Changing these settings restarts SLURM for the whole cluster, so this file runs in the serial CI
# step of the namespace tests (tagged namespace too), on a cluster of its own.

SCRATCH=/scratch
SCRATCH_DIRS="${SCRATCH}/slurm-%j ${SCRATCH}/%j.d"

# The job holds a file open in each directory, on these fds, for its whole life
SCRATCH_FD=3
SCRATCH_D_FD=4

# Set slurm.scratch_dirs(_max_size) through the engine's CEDANA_* variables, on the nodes that
# run jobs and the controller, whose cedana-slurm setup writes plugstack.conf
_set_engine_setting() {
    local var="$1" value="$2" c
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec -e "$var=$value" "$c" /usr/local/bin/cedana --merge-config version >/dev/null 2>&1 || {
            error_log "Failed to set $var on $c"
            return 1
        }
    done
}

# Remove the slurm.scratch_* settings, keeping config.json's owner and mode
_reset_engine_settings() {
    local c
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec "$c" sh -c '
            f=/etc/cedana/config.json
            jq "del(.slurm.scratch_dirs, .slurm.scratch_dirs_max_size)" "$f" >"$f.new" &&
                cat "$f.new" >"$f" && rm -f "$f.new"
        ' || error_log "Failed to reset the scratch settings on $c"
    done
}

# Write plugstack.conf's spank_cedana.so line from the engine's settings, as a site would. The
# overlay apply or reset after it copies plugstack.conf to the compute nodes.
_run_setup() {
    docker exec "$SLURM_CONTROLLER_CONTAINER" cedana-slurm setup --node-role controller >&"${OUTPUT_FD}" 2>&1 || {
        error_log "cedana-slurm setup failed on $SLURM_CONTROLLER_CONTAINER"
        return 1
    }
}

setup_file() {
    # The site's scripts, as Pitt's: the Prolog makes the directories (as root, before the job),
    # the TaskProlog points the job at them, the Epilog removes them
    cat >"$BATS_FILE_TMPDIR/scratch-prolog.sh" <<EOF
#!/bin/bash
mkdir -m 777 ${SCRATCH}/slurm-\$SLURM_JOB_ID && chown \$SLURM_JOB_USER ${SCRATCH}/slurm-\$SLURM_JOB_ID
mkdir -m 700 ${SCRATCH}/\$SLURM_JOB_ID.d && chown \$SLURM_JOB_USER ${SCRATCH}/\$SLURM_JOB_ID.d
exit 0
EOF
    cat >"$BATS_FILE_TMPDIR/scratch-taskprolog.sh" <<EOF
#!/bin/bash
echo "export TMPDIR=${SCRATCH}/slurm-\$SLURM_JOB_ID"
echo "export SLURM_SCRATCH=${SCRATCH}/slurm-\$SLURM_JOB_ID"
echo "export SCRATCH_D=${SCRATCH}/\$SLURM_JOB_ID.d"
EOF
    cat >"$BATS_FILE_TMPDIR/scratch-epilog.sh" <<EOF
#!/bin/bash
rm -rf ${SCRATCH}/slurm-\$SLURM_JOB_ID ${SCRATCH}/\$SLURM_JOB_ID.d
exit 0
EOF

    # The job works in its directories, holding a file open in each, and logs a count to the first
    cat >"$BATS_FILE_TMPDIR/scratch.sbatch" <<EOF
#!/bin/bash
#SBATCH --job-name=scratch
#SBATCH --output=scratch-%j.out
#SBATCH --cpus-per-task=1
#SBATCH --mem=100M
samples="\$PWD"
cd "\$TMPDIR"
echo "\$TMPDIR" >where
echo second >"\$SCRATCH_D/second"
exec ${SCRATCH_D_FD}>"\$SCRATCH_D/held"
exec ${SCRATCH_FD}>"\$TMPDIR/held"
bash "\$samples/cpu_smr/counting.sh" >&${SCRATCH_FD}
EOF

    local c
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec "$c" install -d -m 0755 -o root -g root "$SCRATCH" || return 1
    done

    _set_engine_setting CEDANA_SLURM_SCRATCH_DIRS "$SCRATCH_DIRS" || return 1
    _run_setup || return 1
    slurm_conf_overlay_apply "$BATS_FILE_TMPDIR/scratch-prolog.sh" "$BATS_FILE_TMPDIR/scratch-taskprolog.sh" \
        "$BATS_FILE_TMPDIR/scratch-epilog.sh" <<'EOF'
Prolog=/etc/slurm/scratch-prolog.sh
TaskProlog=/etc/slurm/scratch-taskprolog.sh
Epilog=/etc/slurm/scratch-epilog.sh
PrologFlags=Alloc
EOF
    # The overlay installs files with the default mode; Slurm runs them, and drains a node whose
    # Prolog it can't run
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec "$c" chmod 0755 /etc/slurm/scratch-prolog.sh /etc/slurm/scratch-taskprolog.sh \
            /etc/slurm/scratch-epilog.sh || return 1
    done

    local line
    for c in $(_slurm_compute_containers); do
        line="$(docker exec "$c" grep -E '^[[:space:]]*required[[:space:]].*spank_cedana\.so' /etc/slurm/plugstack.conf)"
        if [[ "$line" != *"scratch=${SCRATCH}/slurm-%j scratch=${SCRATCH}/%j.d"* ]]; then
            error_log "plugstack.conf on $c has no scratch= arguments: $line"
            return 1
        fi
    done
}

teardown_file() {
    _reset_engine_settings
    _run_setup
    slurm_conf_overlay_reset
    local c
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec "$c" rm -rf "$SCRATCH"
    done
}

teardown() {
    cancel_slurm_job "${job:-}"
}

# The job's directory, from its environment as its TaskProlog set it: the path it knows
_job_dir() {
    local host="$1" pid="$2" var="$3"
    docker exec "$host" sh -c "tr '\\0' '\\n' </proc/$pid/environ" | sed -n "s/^${var}=//p"
}

# The job keeps knowing its directories by the paths it had on its first run, finds there what it
# had, still holds its files, and only Cedana's view, never another user's file, came along
_check_scratch() {
    local phase="$1" job_id="$2" host="$3" pid="$4"
    local saved="$BATS_TEST_TMPDIR/scratch" var dir entries fd

    for var in TMPDIR SCRATCH_D; do
        dir="$(_job_dir "$host" "$pid" "$var")"
        [ -n "$dir" ] || {
            error_log "[$phase] job $job_id has no $var in its environment"
            return 1
        }
        if [ "$phase" = "pre-dump" ] && [ ! -f "$saved.$var.path" ]; then
            echo "$dir" >"$saved.$var.path"
        elif [ "$dir" != "$(cat "$saved.$var.path")" ]; then
            error_log "[$phase] job $job_id: $var is $dir, not $(cat "$saved.$var.path") as on its first run"
            return 1
        fi

        # Through the job's own view, where the path may be an alias
        entries="$(docker exec "$host" ls -A "/proc/${pid}/root${dir}/")" || {
            error_log "[$phase] job $job_id: $dir doesn't lead anywhere in its view"
            return 1
        }
        sort <<<"$entries" >"$saved.$var.$phase"
        info_log "[$phase] job $job_id: $var=$dir holds $(tr '\n' ' ' <"$saved.$var.$phase")"
        if [ "$phase" = "post-restore" ] && ! diff "$saved.$var.pre-dump" "$saved.$var.$phase" >"$saved.diff"; then
            error_log "[$phase] job $job_id: $dir differs from before the dump: $(tr '\n' ' ' <"$saved.diff")"
            return 1
        fi
    done

    # The open files are the ones in those directories, with their contents
    for fd in "$SCRATCH_FD" "$SCRATCH_D_FD"; do
        docker exec "$host" cat "/proc/${pid}/fd/${fd}" >"$saved.fd$fd.$phase" 2>/dev/null || {
            error_log "[$phase] job $job_id does not hold fd $fd"
            return 1
        }
        if [ "$phase" = "post-restore" ] &&
            ! head -c "$(wc -c <"$saved.fd$fd.pre-dump")" "$saved.fd$fd.$phase" | cmp -s - "$saved.fd$fd.pre-dump"; then
            error_log "[$phase] job $job_id lost what it wrote to fd $fd before the dump"
            return 1
        fi
    done

    dir="$(cat "$saved.TMPDIR.path")"
    if [ "$phase" = "pre-dump" ]; then
        # Another user's file, in the directory anyone may write to: never part of the checkpoint
        docker exec "$host" sh -c "echo planted >'/proc/${pid}/root${dir}/planted'" || return 1
    elif [ "$dir" != "${SCRATCH}/slurm-${job_id}" ] &&
        ! docker exec "$host" grep -q " ${SCRATCH} .* - tmpfs cedana-scratch " "/proc/${pid}/mountinfo"; then
        # Known by another job's path: only the view makes it lead here
        error_log "[$phase] job $job_id knows $dir, but has no view of $SCRATCH"
        return 1
    fi
}

_check_scratch_job() {
    _run_job_checks "$1" "$2" _check_scratch
}

# Restored twice, each time into another job ID: the second dump is of a job that knows its
# directories only through the view
# bats test_tags=dump,restore,samples
@test "Scratch: a job restored into new job IDs finds its directories at the paths it knew" {
    SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_check_scratch_job \
        test_slurm_job SUBMIT_DUMP_RESTORE_DUMP_RESTORE "$BATS_FILE_TMPDIR/scratch.sbatch" 15
}

# Requeued under its own job ID: the site's Epilog removed the directories, its Prolog made them
# again, empty, and the restore fills them. The paths are the job's own, so no view is needed.
# bats test_tags=dump,restore,samples
@test "Scratch: a job checkpointed on demand and requeued finds its directories' contents" {
    job=$(SLURM_CEDANA_SIGNAL='' slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    _run_job_checks pre-dump "$job" _check_scratch

    slurm_submit_exec scancel -b -s USR1 "$job"
    _wait_monitor_logged "$job" 120 "attempt ended" attempt=0 held=true
    # Release once Slurm shows the hold; earlier, the release has nothing to release
    for _ in $(seq 60); do
        slurm_exec squeue -h -j "$job" -o %r | grep -qi held && break
        sleep 2
    done
    slurm_submit_exec scontrol release "$job"
    # The release waits out Slurm's requeue delay (2 min by default). The checks need the restored
    # workload, not attempt 0's, whose line the monitor logged first.
    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=restore
    _wait_monitor_logged "$job" 120 "workload running" attempt=1
    _run_job_checks post-restore "$job" _check_scratch
}

# A requeue with nothing to restore starts over in the directories the site made for it again
# bats test_tags=samples
@test "Scratch: a job requeued before any checkpoint starts over in its directories" {
    job=$(SLURM_CEDANA_SIGNAL='' slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    slurm_exec scontrol requeue "$job"
    _wait_monitor_logged "$job" 480 "attempt started" attempt=1 start=fresh
    _wait_monitor_logged "$job" 60 "workload running" attempt=1

    local host pid
    host="$(_get_batch_host "$job")"
    pid="$(_monitored_pid "$host" "$job")"
    [ "$(_job_dir "$host" "$pid" TMPDIR)" = "${SCRATCH}/slurm-${job}" ]
    docker exec "$host" test -f "/proc/${pid}/root${SCRATCH}/slurm-${job}/where"
}

# More than slurm.scratch_dirs_max_size: no checkpoint, and the job's output says why
# bats test_tags=dump
@test "Scratch: a checkpoint of directories over the size limit is refused, saying why in the job's output" {
    _set_engine_setting CEDANA_SLURM_SCRATCH_DIRS_MAX_SIZE 16
    job=$(SLURM_CEDANA_SIGNAL='' slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    slurm_submit_exec scancel -b -s USR1 "$job"
    _wait_monitor_logged "$job" 120 "checkpoint failed" attempt=0
    _set_engine_setting CEDANA_SLURM_SCRATCH_DIRS_MAX_SIZE $((10 << 30))
    _job_output_has "$job" "scratch_dirs_max_size"
}
