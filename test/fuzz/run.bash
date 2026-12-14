#!/usr/bin/env bash
#   run.bash <rendered_dir> <results_dir>
#
# Job envelopes are captured through SLURM_JOB_CHECK, which slurm.bash invokes
# at pre-dump and post-restore. A sequence that produces candidates is re-run
# with checkpointing off (the control) and then repeated, both on this cluster
# while it is up. Exits 0 if every sequence ran; candidates are reported, not
# failed, and triaged elsewhere.

set -uo pipefail

FUZZ_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# The helpers run under bats and make everywhere else, and read these from them.
export BATS_RETRIES="${BATS_RETRIES:-0}"
export BATS_FILE_TMPDIR="${BATS_FILE_TMPDIR:-$(mktemp -d)}"
export BATS_TEST_DESCRIPTION="${BATS_TEST_DESCRIPTION:-fuzz}"
export DEBUG="${DEBUG:-0}"
export GPU="${GPU:-0}"

# slurm.bash does not pull in utils.bash, which is where the log helpers live.
# shellcheck source=/dev/null
source "${FUZZ_DIR}/../helpers/utils.bash"
# shellcheck source=/dev/null
source "${FUZZ_DIR}/../helpers/slurm.bash"

RENDERED="${1:?usage: run.bash <rendered_dir> <results_dir>}"
RESULTS="${2:?usage: run.bash <rendered_dir> <results_dir>}"

PROBE="${FUZZ_PROBE:-${FUZZ_DIR}/probe.bash}"
FUZZ_REPEATS="${FUZZ_REPEATS:-3}"
# Seconds after the dump is issued before a during_dump event fires.
FUZZ_DUMP_RACE_DELAY="${FUZZ_DUMP_RACE_DELAY:-2}"

RAN=0
TOTAL_CANDIDATES=0

# Per pass.
PASS_CANDIDATES=0
PASS_CONTROL=0
FUZZ_CAPTURE_PREFIX=""

# A user action goes through the submission host as the submit user, the same
# interface a customer has. A harness action is an administrator one and runs on
# the controller. Nothing under test may use the second path.
_fire_event() {
    local kind="$1" actor="$2" job_id="$3" host

    case "$kind" in
    scancel)
        info_log "run: [${actor}] scancel ${job_id}"
        if [ "$actor" = harness ]; then
            slurm_exec scancel "$job_id" || true
        else
            slurm_submit_exec scancel "$job_id" || true
        fi
        ;;
    requeue)
        info_log "run: [${actor}] requeue ${job_id}"
        slurm_submit_exec scontrol requeue "$job_id" || true
        ;;
    timelimit)
        info_log "run: [${actor}] shrink TimeLimit on ${job_id}"
        slurm_exec scontrol update "JobId=${job_id}" TimeLimit=00:00:30 || true
        ;;
    node_drain)
        host="$(_get_batch_host "$job_id")"
        [ -n "$host" ] || {
            error_log "run: node_drain: no batch host for ${job_id}"
            return 0
        }
        info_log "run: [harness] drain ${host}"
        slurm_exec scontrol update "NodeName=${host}" State=DRAIN Reason=fuzz || true
        ;;
    esac
}

_fire_events_at() {
    local want="$1" job_id="$2" event kind at actor

    [ -n "${FUZZ_EVENTS:-}" ] || return 0

    for event in ${FUZZ_EVENTS//,/ }; do
        IFS=: read -r kind at actor <<<"$event"
        [ "$at" = "$want" ] || continue

        if [ "$at" = during_dump ]; then
            (
                sleep "$FUZZ_DUMP_RACE_DELAY"
                _fire_event "$kind" "$actor" "$job_id"
            ) &
        else
            _fire_event "$kind" "$actor" "$job_id"
        fi
    done
}

_fuzz_probe_hook() {
    local phase="$1" job_id="$2"

    case "$phase" in
    pre-dump)
        bash "$PROBE" job "$job_id" "${FUZZ_CAPTURE_PREFIX}.pre.job"
        bash "$PROBE" output "$job_id" "${FUZZ_CAPTURE_PREFIX}.pre.out"
        _fire_events_at steady_state "$job_id"
        _fire_events_at during_dump "$job_id"
        ;;
    post-restore)
        bash "$PROBE" job "$job_id" "${FUZZ_CAPTURE_PREFIX}.post.job"
        bash "$PROBE" output "$job_id" "${FUZZ_CAPTURE_PREFIX}.post.out"
        _fire_events_at after_restore "$job_id"
        ;;
    esac
    return 0
}

_assert_events_supported() {
    local events="$1" event kind at actor
    [ -n "$events" ] || return 0

    for event in ${events//,/ }; do
        IFS=: read -r kind at actor <<<"$event"

        case "$at" in
        steady_state | during_dump | after_restore) ;;
        *)
            error_log "run: '${event}': unknown phase '${at}'"
            return 1
            ;;
        esac

        case "${kind}:${actor}" in
        node_drain:harness | scancel:* | requeue:user | timelimit:*) ;;
        node_drain:*)
            error_log "run: '${event}': node_drain is an administrator action, actor must be harness"
            return 1
            ;;
        *)
            error_log "run: '${event}': unsupported kind or actor"
            return 1
            ;;
        esac
    done
}

_record_candidate() {
    local seq_id="$1" job_id="$2" kind="$3" diff_file="$4"

    PASS_CANDIDATES=$((PASS_CANDIDATES + 1))
    echo "CANDIDATE ${seq_id}/${job_id} ${kind}"
    sed 's/^/    /' "$diff_file"
}

_run_job() {
    local seq_id="$1" job_id="$2" seq_dir="$3" out_dir="$4"
    local sbatch_file="${seq_dir}/${job_id}.sbatch"
    local method rc=0

    # shellcheck source=/dev/null
    source "${seq_dir}/${job_id}.spec"

    _assert_events_supported "${FUZZ_EVENTS:-}" || return 1

    FUZZ_CAPTURE_PREFIX="${out_dir}/${job_id}"
    method="$FUZZ_CR_METHOD"
    [ "$PASS_CONTROL" = "1" ] && method=none

    info_log "run: ${seq_id}/${job_id} method=${method} sequence=${FUZZ_CR_SEQUENCE}"

    if [ "$method" = "none" ]; then
        SLURM_CEDANA=0 \
            SLURM_JOB_SUBMIT=slurm_submit_script \
            test_slurm_job SUBMIT "$sbatch_file" "$FUZZ_DUMP_WAIT" "$FUZZ_DUMP_TIMEOUT" || rc=$?
    else
        SLURM_JOB_SUBMIT=slurm_submit_script \
            SLURM_JOB_CHECK=_fuzz_probe_hook \
            test_slurm_job "$FUZZ_CR_SEQUENCE" "$sbatch_file" \
            "$FUZZ_DUMP_WAIT" "$FUZZ_DUMP_TIMEOUT" || rc=$?
    fi

    # A during_dump event is backgrounded; do not probe until it has fired.
    wait

    if [ -s "${out_dir}/${job_id}.pre.job" ] && [ -s "${out_dir}/${job_id}.post.job" ]; then
        bash "$PROBE" compare \
            "${out_dir}/${job_id}.pre.job" \
            "${out_dir}/${job_id}.post.job" \
            "${out_dir}/${job_id}.job.diff" ||
            _record_candidate "$seq_id" "$job_id" "envelope-changed-across-restore" \
                "${out_dir}/${job_id}.job.diff"
    fi

    # The output file must grow across a restore, never shrink. A plain diff
    # cannot say this: the file is meant to change.
    if [ -s "${out_dir}/${job_id}.pre.out" ] && [ -s "${out_dir}/${job_id}.post.out" ]; then
        local pre_lines post_lines
        pre_lines="$(sed -n 's/^lines=//p' "${out_dir}/${job_id}.pre.out")"
        post_lines="$(sed -n 's/^lines=//p' "${out_dir}/${job_id}.post.out")"
        if [ "${post_lines:-0}" -lt "${pre_lines:-0}" ]; then
            printf 'output shrank across the restore: %s -> %s lines\n' \
                "$pre_lines" "$post_lines" >"${out_dir}/${job_id}.output.diff"
            _record_candidate "$seq_id" "$job_id" "output-truncated-on-restore" \
                "${out_dir}/${job_id}.output.diff"
        fi
    fi

    bash "$PROBE" node "${out_dir}/${job_id}.node"
    bash "$PROBE" compare \
        "${out_dir}/baseline.node" \
        "${out_dir}/${job_id}.node" \
        "${out_dir}/${job_id}.node.diff" ||
        _record_candidate "$seq_id" "$job_id" "residue-after-job" \
            "${out_dir}/${job_id}.node.diff"

    return "$rc"
}

# Runs every job of a sequence into out_dir and leaves the count in
# PASS_CANDIDATES. PASS_CONTROL=1 turns checkpointing off for the whole pass.
_run_pass() {
    local seq_id="$1" out_dir="$2"
    local seq_dir="${RENDERED}/${seq_id}"
    local job_id

    PASS_CANDIDATES=0
    mkdir -p "$out_dir"

    bash "$PROBE" node "${out_dir}/baseline.node"

    while IFS= read -r job_id; do
        [ -n "$job_id" ] || continue
        _run_job "$seq_id" "$job_id" "$seq_dir" "$out_dir" || true
    done <"${seq_dir}/order"

    echo "$PASS_CANDIDATES" >"${out_dir}/candidates"
}

# Control run, then repeats. Mechanical, and cheap next to standing up the
# cluster, so both happen here rather than in a later dispatch.
_verify_sequence() {
    local seq_id="$1" out_dir="$2"
    local control_candidates i repeats_with_candidates=0 verdict

    info_log "run: ${seq_id}: control run, checkpointing off"
    PASS_CONTROL=1
    _run_pass "$seq_id" "${out_dir}/control"
    PASS_CONTROL=0
    control_candidates="$PASS_CANDIDATES"

    if [ "$control_candidates" -gt 0 ]; then
        verdict="workload-or-environment"
        info_log "run: ${seq_id}: control run also produced candidates"
    else
        for i in $(seq 1 "$FUZZ_REPEATS"); do
            info_log "run: ${seq_id}: repeat ${i}/${FUZZ_REPEATS}"
            _run_pass "$seq_id" "${out_dir}/repeat-${i}"
            [ "$PASS_CANDIDATES" -gt 0 ] &&
                repeats_with_candidates=$((repeats_with_candidates + 1))
        done

        if [ "$repeats_with_candidates" -eq "$FUZZ_REPEATS" ]; then
            verdict="deterministic"
        elif [ "$repeats_with_candidates" -eq 0 ]; then
            verdict="not-reproduced"
        else
            verdict="flaky"
        fi
    fi

    {
        echo "verdict=${verdict}"
        echo "control_candidates=${control_candidates}"
        echo "repeats=${FUZZ_REPEATS}"
        echo "repeats_with_candidates=${repeats_with_candidates}"
    } >"${out_dir}/verdict"

    info_log "run: ${seq_id}: verdict ${verdict}"
}

_run_sequence() {
    local seq_id="$1"
    local out_dir="${RESULTS}/${seq_id}"

    mkdir -p "$out_dir"
    cp "${RENDERED}/${seq_id}/hypothesis" "${out_dir}/hypothesis"

    info_log "run: sequence ${seq_id}"
    info_log "run: hypothesis: $(cat "${out_dir}/hypothesis")"

    _run_pass "$seq_id" "$out_dir"
    RAN=$((RAN + 1))
    TOTAL_CANDIDATES=$((TOTAL_CANDIDATES + PASS_CANDIDATES))

    if [ "$PASS_CANDIDATES" -gt 0 ]; then
        _verify_sequence "$seq_id" "$out_dir"
    else
        echo "verdict=clean" >"${out_dir}/verdict"
    fi
}

[ -f "${RENDERED}/sequences.txt" ] || {
    echo "run: no sequences.txt in ${RENDERED}; was the plan rendered?" >&2
    exit 1
}

mkdir -p "$RESULTS"

while IFS= read -r seq; do
    [ -n "$seq" ] || continue
    _run_sequence "$seq"
done <"${RENDERED}/sequences.txt"

{
    printf 'sequences_run=%d\ncandidates=%d\n' "$RAN" "$TOTAL_CANDIDATES"
    for seq in $(cat "${RENDERED}/sequences.txt"); do
        [ -f "${RESULTS}/${seq}/verdict" ] || continue
        printf '%s %s\n' "$seq" "$(sed -n 's/^verdict=//p' "${RESULTS}/${seq}/verdict")"
    done
} | tee "${RESULTS}/summary.txt"

[ "$RAN" -gt 0 ] || exit 1
exit 0
