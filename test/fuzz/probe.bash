#!/usr/bin/env bash
#   probe.bash job <job_id> <out_file>
#   probe.bash node <out_file>
#   probe.bash output <job_id> <out_file>
#   probe.bash compare <before> <after> <out>
#
# Captures are sorted key=value lines. Confirmed benign drift goes in _normalize.

set -euo pipefail

HELPERS_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../helpers" && pwd)"
# shellcheck source=/dev/null
source "${HELPERS_DIR}/slurm_setup.bash"

# Job fields that must survive a restore unchanged. Anything else scontrol
# reports is dropped.
JOB_INVARIANTS=(
    JobName UserId GroupId Partition
    NumNodes NumCPUs NumTasks CPUs/Task
    TRES ReqTRES Gres TresPerTask TresPerNode
    TimeLimit WorkDir StdOut StdErr StdIn
    ArrayJobId ArrayTaskId ArrayTaskThrottle
    Requeue Restarts OverSubscribe Contiguous
)

_normalize() {
    sed -E \
        -e 's/[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}/<UUID>/g' \
        -e 's/cedana-slurm-task-[0-9]+-[0-9a-fx]+/cedana-slurm-task-<JOB>-<UUID>/g' \
        -e 's/\b[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\b/<TIME>/g' \
        -e 's/\b[0-9]{2}:[0-9]{2}:[0-9]{2}\b/<TIME>/g' \
        -e 's/job_([0-9]+)/job_<JOB>/g' \
        -e 's/-([0-9]{3,})\.(out|err)\b/-<JOB>.\2/g' \
        -e 's/\b[0-9]{3,}\b/<N>/g'
}

_capture_job() {
    local job_id="$1" field value line

    {
        for field in "${JOB_INVARIANTS[@]}"; do
            value="$(
                slurm_exec scontrol show job "$job_id" 2>/dev/null |
                    tr ' ' '\n' |
                    grep -oP "^${field}=\K.*" || true
            )"
            [ -n "$value" ] || continue
            while IFS= read -r line; do
                [ -n "$line" ] || continue
                echo "job/${field}=${line}"
            done <<<"$value"
        done
    } | sort -u
}

# Lines in the job's StdOut. grep -a because a restore reopens the file with
# O_TRUNC and it reads back sparse.
_capture_output() {
    local job_id="$1" path

    path="$(
        slurm_exec scontrol show job "$job_id" 2>/dev/null |
            tr ' ' '\n' | grep -oP '^StdOut=\K.*' | head -1 || true
    )"

    if [ -z "$path" ]; then
        echo "lines=0"
        echo "path="
        return 0
    fi

    echo "lines=$(slurm_exec sh -c "grep -ac '' '$path' 2>/dev/null || echo 0")"
    echo "path=${path}"
}

_capture_node() {
    local container

    {
        for container in $(_slurm_compute_containers); do
            docker exec "$container" sh -c '
                ps -eo args= 2>/dev/null | grep -i cedana | grep -v grep |
                    sed "s/^/proc=/" || true

                grep -o "@cedana-slurm-task-[^ ]*" /proc/net/unix 2>/dev/null |
                    sed "s/^/sock=/" || true

                find /sys/fs/cgroup -maxdepth 5 -type d -name "*slurm*" 2>/dev/null |
                    sed "s/^/cgroup=/" || true

                find /var/spool/slurmd /var/lib/cedana -maxdepth 3 2>/dev/null |
                    sed "s/^/file=/" || true

                if command -v nvidia-smi >/dev/null 2>&1; then
                    nvidia-smi --query-compute-apps=process_name,used_memory \
                        --format=csv,noheader 2>/dev/null |
                        sed "s/^/gpu_app=/" || true
                    nvidia-smi --query-gpu=memory.used --format=csv,noheader 2>/dev/null |
                        sed "s/^/gpu_mem=/" || true
                fi

                mount 2>/dev/null | grep -E "cedana|job_container" |
                    sed "s/^/mount=/" || true
            ' 2>/dev/null | sed "s|^|node/${container}/|" || true
        done

        slurm_exec sinfo --noheader --format='%n %T' 2>/dev/null |
            sed 's/^/node\/sinfo=/' || true
    } | sort -u
}

_compare() {
    local before="$1" after="$2" out="$3"
    local nb na

    nb="$(mktemp)"
    na="$(mktemp)"
    trap 'rm -f "$nb" "$na"' RETURN

    _normalize <"$before" | sort -u >"$nb"
    _normalize <"$after" | sort -u >"$na"

    if diff -u --label "$(basename "$before")" --label "$(basename "$after")" \
        "$nb" "$na" >"$out"; then
        : >"$out"
        return 0
    fi
    return 1
}

case "${1:-}" in
job)
    _capture_job "${2:?usage: probe.bash job <job_id> <out_file>}" \
        >"${3:?usage: probe.bash job <job_id> <out_file>}"
    ;;
node)
    _capture_node >"${2:?usage: probe.bash node <out_file>}"
    ;;
output)
    _capture_output "${2:?usage: probe.bash output <job_id> <out_file>}" \
        >"${3:?usage: probe.bash output <job_id> <out_file>}"
    ;;
compare)
    _compare "${2:?}" "${3:?}" "${4:?usage: probe.bash compare <before> <after> <out>}"
    ;;
*)
    echo "usage: probe.bash {job <id> <out> | node <out> | output <id> <out> | compare <a> <b> <out>}" >&2
    exit 2
    ;;
esac
