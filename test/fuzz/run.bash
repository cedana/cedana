#!/usr/bin/env bash
#   run.bash <rendered_dir> <results_dir>
#
# Job envelopes are captured through SLURM_JOB_CHECK, which slurm.bash invokes
# at pre-dump and post-restore. Exits 0 if every sequence ran; a non-empty
# comparison is reported as a candidate and triaged elsewhere.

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

PROBE="${FUZZ_DIR}/probe.bash"
CANDIDATES=0
RAN=0

# Set per job so the SLURM_JOB_CHECK hook knows where to write.
FUZZ_CAPTURE_PREFIX=""

_fuzz_probe_hook() {
    local phase="$1" job_id="$2"

    case "$phase" in
    pre-dump) bash "$PROBE" job "$job_id" "${FUZZ_CAPTURE_PREFIX}.pre.job" ;;
    post-restore) bash "$PROBE" job "$job_id" "${FUZZ_CAPTURE_PREFIX}.post.job" ;;
    esac
    return 0
}

_assert_events_supported() {
    local events="$1" event
    [ -n "$events" ] || return 0

    for event in ${events//,/ }; do
        case "$event" in
        *) # No event kind is driven by the harness yet.
            error_log "run: event '${event}' is declared in the plan but not implemented"
            return 1
            ;;
        esac
    done
}

_record_candidate() {
    local seq_id="$1" job_id="$2" kind="$3" diff_file="$4"

    CANDIDATES=$((CANDIDATES + 1))
    echo "CANDIDATE ${seq_id}/${job_id} ${kind}"
    sed 's/^/    /' "$diff_file"
}

_run_job() {
    local seq_id="$1" job_id="$2" seq_dir="$3" out_dir="$4"
    local sbatch_file="${seq_dir}/${job_id}.sbatch"
    local rc=0

    # shellcheck source=/dev/null
    source "${seq_dir}/${job_id}.spec"

    _assert_events_supported "${FUZZ_EVENTS:-}" || return 1

    FUZZ_CAPTURE_PREFIX="${out_dir}/${job_id}"

    info_log "run: ${seq_id}/${job_id} method=${FUZZ_CR_METHOD} sequence=${FUZZ_CR_SEQUENCE}"

    if [ "$FUZZ_CR_METHOD" = "none" ]; then
        SLURM_CEDANA=0 \
            SLURM_JOB_SUBMIT=slurm_submit_script \
            test_slurm_job SUBMIT "$sbatch_file" "$FUZZ_DUMP_WAIT" "$FUZZ_DUMP_TIMEOUT" || rc=$?
    else
        SLURM_JOB_SUBMIT=slurm_submit_script \
            SLURM_JOB_CHECK=_fuzz_probe_hook \
            test_slurm_job "$FUZZ_CR_SEQUENCE" "$sbatch_file" \
            "$FUZZ_DUMP_WAIT" "$FUZZ_DUMP_TIMEOUT" || rc=$?
    fi

    if [ -s "${out_dir}/${job_id}.pre.job" ] && [ -s "${out_dir}/${job_id}.post.job" ]; then
        bash "$PROBE" compare \
            "${out_dir}/${job_id}.pre.job" \
            "${out_dir}/${job_id}.post.job" \
            "${out_dir}/${job_id}.job.diff" ||
            _record_candidate "$seq_id" "$job_id" "envelope-changed-across-restore" \
                "${out_dir}/${job_id}.job.diff"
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

_run_sequence() {
    local seq_id="$1"
    local seq_dir="${RENDERED}/${seq_id}"
    local out_dir="${RESULTS}/${seq_id}"
    local job_id rc=0

    mkdir -p "$out_dir"
    cp "${seq_dir}/hypothesis" "${out_dir}/hypothesis"

    info_log "run: sequence ${seq_id}"
    info_log "run: hypothesis: $(cat "${seq_dir}/hypothesis")"

    bash "$PROBE" node "${out_dir}/baseline.node"

    while IFS= read -r job_id; do
        [ -n "$job_id" ] || continue
        _run_job "$seq_id" "$job_id" "$seq_dir" "$out_dir" || rc=$?
    done <"${seq_dir}/order"

    RAN=$((RAN + 1))
    return "$rc"
}

[ -f "${RENDERED}/sequences.txt" ] || {
    echo "run: no sequences.txt in ${RENDERED}; was the plan rendered?" >&2
    exit 1
}

mkdir -p "$RESULTS"

while IFS= read -r seq; do
    [ -n "$seq" ] || continue
    _run_sequence "$seq" || true
done <"${RENDERED}/sequences.txt"

printf 'sequences_run=%d\ncandidates=%d\n' "$RAN" "$CANDIDATES" |
    tee "${RESULTS}/summary.txt"

[ "$RAN" -gt 0 ] || exit 1
exit 0
