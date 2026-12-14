#!/usr/bin/env bash
#   render.bash <plan.json> <out_dir> [samples_dir]
#
# Writes per sequence: order, hypothesis, <job>.sbatch and <job>.spec.
#
# --cedana and --signal are not emitted here. _slurm_sbatch adds them from
# SLURM_CEDANA, so a control run (cr.method "none") is SLURM_CEDANA=0.

set -euo pipefail

PLAN="${1:?usage: render.bash <plan.json> <out_dir> [samples_dir]}"
OUT_DIR="${2:?usage: render.bash <plan.json> <out_dir> [samples_dir]}"
SAMPLES_DIR="${3:-/data/cedana-samples}"

command -v jq >/dev/null || {
    echo "render: jq is required" >&2
    exit 1
}

[ -f "$PLAN" ] || {
    echo "render: no such plan: $PLAN" >&2
    exit 1
}

version="$(jq -r '.plan_version' "$PLAN")"
[ "$version" = "1" ] || {
    echo "render: unsupported plan_version: $version" >&2
    exit 1
}

mkdir -p "$OUT_DIR"

# Strips the #SBATCH directives render owns, so a sample cannot override them.
_strip_owned_directives() {
    grep -viE '^#SBATCH[[:space:]]+--(job-name|output|error|cpus-per-task|ntasks|nodes|mem|gres|time|partition|open-mode|array|cedana|signal)\b' || true
}

_envelope_directives() {
    local envelope="$1"

    jq -r '
        to_entries[]
        | . as $e
        | {
            cpus_per_task: "--cpus-per-task",
            ntasks:        "--ntasks",
            nodes:         "--nodes",
            mem:           "--mem",
            gres:          "--gres",
            time:          "--time",
            partition:     "--partition",
            open_mode:     "--open-mode",
            array:         "--array"
          } as $flags
        | select($flags[$e.key] != null)
        | "#SBATCH \($flags[$e.key])=\($e.value)"
    ' <<<"$envelope"
}

_render_job() {
    local seq_id="$1" job="$2" seq_dir="$3"
    local job_id workload class envelope name sbatch_file

    job_id="$(jq -r '.id' <<<"$job")"
    workload="$(jq -c '.workload' <<<"$job")"
    class="$(jq -r '.class' <<<"$workload")"
    envelope="$(jq -c '.envelope // {}' <<<"$job")"
    name="fuzz-${seq_id}-${job_id}"
    sbatch_file="${seq_dir}/${job_id}.sbatch"

    {
        echo "#!/bin/bash"
        echo "#SBATCH --job-name=${name}"
        echo "#SBATCH --output=${name}-%j.out"
        echo "#SBATCH --error=${name}-%j.err"
        _envelope_directives "$envelope"
        echo

        case "$class" in
        sample)
            local rel src
            rel="$(jq -r '.path' <<<"$workload")"
            src="${SAMPLES_DIR}/slurm/${rel}"
            [ -f "$src" ] || {
                echo "render: sample not found: $src" >&2
                return 1
            }
            tail -n +2 "$src" | _strip_owned_directives
            ;;
        script)
            local interpreter
            interpreter="$(jq -r '.interpreter // "bash"' <<<"$workload")"
            if [ "$interpreter" = "python3" ]; then
                echo "python3 -u - <<'FUZZ_PROGRAM_EOF'"
                jq -r '.body' <<<"$workload"
                echo "FUZZ_PROGRAM_EOF"
            else
                jq -r '.body' <<<"$workload"
            fi
            ;;
        *)
            echo "render: unknown workload class: $class" >&2
            return 1
            ;;
        esac
    } >"$sbatch_file"

    chmod +x "$sbatch_file"

    jq -r --arg name "$name" '
        "FUZZ_JOB_NAME=\($name)",
        "FUZZ_CR_METHOD=\(.cr.method)",
        "FUZZ_CR_SEQUENCE=\(.cr.sequence // "SUBMIT_DUMP_RESTORE")",
        "FUZZ_DUMP_WAIT=\(.cr.dump_wait // 20)",
        "FUZZ_DUMP_TIMEOUT=\(.cr.dump_timeout // 180)",
        "FUZZ_USER=\(.user // "")",
        "FUZZ_CONCURRENT=\(if .concurrent then 1 else 0 end)",
        "FUZZ_EVENTS=\((.events // []) | map("\(.kind):\(.at):\(.actor // "user")") | join(","))"
    ' <<<"$job" >"${seq_dir}/${job_id}.spec"
}

sequences="$(jq -c '.sequences[]' "$PLAN")"
: >"${OUT_DIR}/sequences.txt"

while IFS= read -r sequence; do
    [ -n "$sequence" ] || continue

    seq_id="$(jq -r '.id' <<<"$sequence")"
    seq_dir="${OUT_DIR}/${seq_id}"
    mkdir -p "$seq_dir"

    jq -r '.hypothesis' <<<"$sequence" >"${seq_dir}/hypothesis"
    jq -r '.jobs[].id' <<<"$sequence" >"${seq_dir}/order"
    echo "$seq_id" >>"${OUT_DIR}/sequences.txt"

    while IFS= read -r job; do
        [ -n "$job" ] || continue
        _render_job "$seq_id" "$job" "$seq_dir"
    done < <(jq -c '.jobs[]' <<<"$sequence")

    echo "render: ${seq_id} -> ${seq_dir} ($(wc -l <"${seq_dir}/order") jobs)"
done <<<"$sequences"
