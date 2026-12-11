#!/usr/bin/env bats

# bats file_tags=slurm,namespace,scratch

load ../helpers/utils
load ../helpers/slurm
load ../helpers/slurm_propagator

##############################
# Scratch Directories        #
##############################

# A site that makes a directory for each job in its Prolog, points the job at it in its TaskProlog,
# and removes it in its Epilog (scratch_dir= in plugstack.conf): a restored job finds it, with its
# contents, at the path it knew, also under another job ID. As at a site with /scratch/slurm-%j
# (mode 777, owned by the job's user), plus a second directory in the same parent.
#
# Changing these settings restarts SLURM for the whole cluster, so this file runs in the serial CI
# step of the namespace tests (tagged namespace too), on a cluster of its own.

SCRATCH=/scratch
SCRATCH_ARGS="scratch_dir=${SCRATCH}/slurm-%j scratch_dir=${SCRATCH}/%j.d"

# The job holds a file open in each directory, on these fds, for its whole life
SCRATCH_FD=3
SCRATCH_D_FD=4

# Set the scratch arguments on spank_cedana.so's line in plugstack.conf, in place of any argument
# other than unprivileged= (misspelled ones too), on the controller (copied to the compute nodes by
# _apply_plugstack) and the host sbatch runs on: a site has the same line on every node
_set_scratch_args() {
    local c
    for c in $(printf '%s\n' "$SLURM_CONTROLLER_CONTAINER" "$(slurm_submission_container)" | sort -u); do
        docker exec -i "$c" sh -s -- "$1" <<'SH' || {
f=/etc/slurm/plugstack.conf
awk -v args="$1" '
    /^[[:space:]]*required[[:space:]].*spank_cedana\.so/ {
        line = ""
        for (i = 1; i <= NF; i++) if (i <= 2 || $i ~ /^unprivileged=/) line = line (line == "" ? "" : " ") $i
        print line (args == "" ? "" : " " args)
        next
    }
    { print }' "$f" >"$f.new" && cat "$f.new" >"$f" && rm -f "$f.new"
SH
            error_log "Failed to set the scratch arguments in plugstack.conf on $c"
            return 1
        }
    done
}

# Copy the controller's plugstack.conf to the compute nodes and restart SLURM, which reads it
_apply_plugstack() {
    _slurm_cancel_all_jobs && _sync_slurm_conf && _restart_slurm_daemons && wait_for_slurm_ready 180
}

# Run cedana-slurm setup on the controller, which rewrites the plugin's line in plugstack.conf
_run_setup() {
    docker exec "$SLURM_CONTROLLER_CONTAINER" cedana-slurm setup --node-role controller >&"${OUTPUT_FD}" 2>&1 || {
        error_log "cedana-slurm setup failed on $SLURM_CONTROLLER_CONTAINER"
        return 1
    }
}

setup_file() {
    # A site's scripts: the Prolog makes the directories (as root, before the job),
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

    # As a site would: the arguments on the plugin's line, which cedana-slurm setup keeps
    _set_scratch_args "$SCRATCH_ARGS" || return 1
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
        if [[ "$line" != *"$SCRATCH_ARGS"* ]]; then
            error_log "plugstack.conf on $c has no scratch_dir= arguments: $line"
            return 1
        fi
    done
}

teardown_file() {
    _set_scratch_args ""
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

# The job writes its count to the file it holds in its first directory, not to its output
_scratch_file_size() {
    _held_file_size "$1" "$SCRATCH_FD"
}

_check_scratch_job() {
    _run_job_checks "$1" "$2" _check_scratch
}

# Restored twice, each time into another job ID: the second dump is of a job that knows its
# directories only through the view
# bats test_tags=dump,restore,samples
@test "Scratch: a job restored into new job IDs finds its directories at the paths it knew" {
    SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_check_scratch_job SLURM_JOB_OUTPUT_SIZE=_scratch_file_size \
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
    # The checks need the restored workload, not attempt 0's, whose line the monitor logged first.
    _wait_requeued_started "$job" attempt=1 start=restore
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
    _wait_requeued_started "$job" attempt=1 start=fresh
    _wait_monitor_logged "$job" 60 "workload running" attempt=1

    local host pid
    host="$(_get_batch_host "$job")"
    pid="$(_monitored_pid "$host" "$job")"
    [ "$(_job_dir "$host" "$pid" TMPDIR)" = "${SCRATCH}/slurm-${job}" ]
    docker exec "$host" test -f "/proc/${pid}/root${SCRATCH}/slurm-${job}/where"
}

# Restored into a new job ID, then checkpointed and requeued: the requeue restores the restored job
# from its own checkpoint, through the view again, and it still knows its directories by the
# paths of its first run
# bats test_tags=dump,restore,samples
@test "Scratch: a job restored into a new job ID, then requeued, finds its directories at the paths it knew" {
    local first
    first=$(SLURM_CEDANA_SIGNAL='' slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$first" ]
    job="$first"
    wait_for_slurm_job_state "$first" RUNNING 90
    _run_job_checks pre-dump "$first" _check_scratch
    slurm_submit_exec scancel -b -s USR1 "$first"
    _wait_monitor_logged "$first" 120 "attempt ended" attempt=0 held=true
    cancel_slurm_job "$first"

    local output
    output=$(slurm_submit_exec -i bash -c 'cd "$1" && shift && exec sbatch "$@"' _ "$SLURM_SCRIPT_WORKDIR" \
        --parsable --cedana --cedana-restore-job="$first" <"$BATS_FILE_TMPDIR/scratch.sbatch" 2>&1)
    job="${output##*$'\n'}"
    [[ "$job" =~ ^[0-9]+$ ]] || {
        error_log "sbatch --cedana-restore-job=$first: $output"
        return 1
    }
    _wait_monitor_logged "$job" 120 "workload running" attempt=0

    slurm_submit_exec scancel -b -s USR1 "$job"
    _wait_monitor_logged "$job" 120 "attempt ended" attempt=0 held=true
    for _ in $(seq 60); do
        slurm_exec squeue -h -j "$job" -o %r | grep -qi held && break
        sleep 2
    done
    slurm_submit_exec scontrol release "$job"
    _wait_requeued_started "$job" attempt=1 start=restore source=own
    _wait_monitor_logged "$job" 120 "workload running" attempt=1
    _run_job_checks post-restore "$job" _check_scratch
}

# More than scratch_dir_max_size=: no checkpoint, and the job's output says why
# bats test_tags=dump
@test "Scratch: a checkpoint of directories over the size limit is refused, saying why in the job's output" {
    _set_scratch_args "$SCRATCH_ARGS scratch_dir_max_size=16"
    _apply_plugstack
    job=$(SLURM_CEDANA_SIGNAL='' slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$job" ]
    wait_for_slurm_job_state "$job" RUNNING 90
    slurm_submit_exec scancel -b -s USR1 "$job"
    _wait_monitor_logged "$job" 120 "checkpoint failed" attempt=0
    _job_output_has "$job" "scratch_dir_max_size"
    _set_scratch_args "$SCRATCH_ARGS"
    _apply_plugstack
}

# With the scratch arguments $1, sbatch refuses a --cedana job, saying $2, and a plain job still
# runs: an argument the plugin can't use must not fail its load, which would fail every submission
_refuses_cedana_jobs() {
    _set_scratch_args "$1" && _apply_plugstack || return 1
    local output
    if output=$(slurm_submit_exec -i bash -c 'cd "$1" && shift && exec sbatch "$@"' _ "$SLURM_SCRIPT_WORKDIR" \
        --parsable --cedana <"$BATS_FILE_TMPDIR/scratch.sbatch" 2>&1); then
        job="${output##*$'\n'}"
        error_log "a --cedana job was submitted: $output"
        return 1
    fi
    [[ "$output" == *"$2"* ]] || {
        error_log "sbatch refused the job without saying '$2': $output"
        return 1
    }
    job=$(SLURM_CEDANA=0 slurm_submit_script "$BATS_FILE_TMPDIR/scratch.sbatch")
    [ -n "$job" ] && wait_for_slurm_job_state "$job" RUNNING 90 || return 1
    _set_scratch_args "$SCRATCH_ARGS" && _apply_plugstack
}

# bats test_tags=submit
@test "Scratch: an invalid scratch argument refuses --cedana jobs, and only those" {
    _refuses_cedana_jobs "scratch_dir=${SCRATCH}/slurm" "invalid argument 'scratch_dir=${SCRATCH}/slurm'" # no %j
    _refuses_cedana_jobs "scratch_dir_max_size=10G" "invalid argument 'scratch_dir_max_size=10G'" # bytes only
    _refuses_cedana_jobs "scratch_dir_max_size=010" "invalid argument 'scratch_dir_max_size=010'" # octal to the engine
    _refuses_cedana_jobs "scratch_dir=${SCRATCH}/slurm-%j scratch_dir=${SCRATCH}/slurm-%j" \
        "invalid argument 'scratch_dir=${SCRATCH}/slurm-%j'" # the same pattern twice
    _refuses_cedana_jobs "scratch_dir=${SCRATCH}/slurm-%j scratch_dir=${SCRATCH}/gpu/slurm-%j" \
        "invalid argument 'scratch_dir=${SCRATCH}/gpu/slurm-%j'" # one parent under the other's
}

# A parent reached through a symlink: the view would be mounted on the real path, where the restore
# doesn't look for it, so a job that needs the view is refused at launch, naming the real path
# bats test_tags=submit
@test "Scratch: a scratch_dir= parent reached through a symlink refuses jobs that need its view" {
    local c output msg="/scratch-link is ${SCRATCH} through a symlink: scratch_dir= must name the real path"
    for c in $(_slurm_compute_containers); do
        docker exec "$c" ln -sfn "$SCRATCH" /scratch-link
    done
    _set_scratch_args "scratch_dir=/scratch-link/slurm-%j" && _apply_plugstack
    output=$(slurm_submit_exec -i bash -c 'cd "$1" && shift && exec sbatch "$@"' _ "$SLURM_SCRIPT_WORKDIR" \
        --parsable --cedana --cedana-checkpoint=scratch-link <"$BATS_FILE_TMPDIR/scratch.sbatch" 2>&1)
    job="${output##*$'\n'}"
    [[ "$job" =~ ^[0-9]+$ ]] || {
        error_log "sbatch --cedana-checkpoint=scratch-link: $output"
        return 1
    }
    local logged=0
    for _ in $(seq 60); do
        for c in $(_slurm_compute_containers); do
            docker exec "$c" grep -qF -- "job $job: $msg" /var/log/slurm/slurmd.log 2>/dev/null && logged=1
        done
        [ "$logged" = 1 ] && break
        sleep 2
    done
    [ "$logged" = 1 ] || {
        error_log "job $job: no launch refusal naming the real path in slurmd.log"
        return 1
    }
    # The job fails, once, and the node stays up: nothing for an administrator to clear
    for _ in $(seq 30); do
        slurm_exec squeue -h -j "$job" 2>/dev/null | grep -q . || break
        sleep 2
    done
    [ "$(slurm_exec sacct -n -X -j "$job" -o State,Restarts -P 2>/dev/null | head -1)" = "FAILED|0" ]
    [ -z "$(slurm_exec sinfo -h -N -o %T 2>/dev/null | grep -iE 'drain|down')" ]
    _set_scratch_args "$SCRATCH_ARGS" && _apply_plugstack
    for c in $(_slurm_compute_containers); do
        docker exec "$c" rm -f /scratch-link
    done
}

# bats test_tags=submit
@test "Scratch: a misspelled plugin argument refuses --cedana jobs, and only those" {
    _refuses_cedana_jobs "scratch_dir_maxsize=10" "invalid argument 'scratch_dir_maxsize=10'"
}
