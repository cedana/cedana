#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,hostile

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator
load ../helpers/apptainer

setup_file() {
    local nodes=()
    # shellcheck disable=SC2207
    nodes=($(_slurm_compute_containers))
    if [ "${#nodes[@]}" -eq 0 ]; then
        skip "no SLURM compute nodes found"
    fi
    local node
    for node in "${nodes[@]}"; do
        if ! docker exec "$node" sh -c 'command -v apptainer >/dev/null 2>&1'; then
            skip "apptainer is not installed on SLURM compute node $node"
        fi
    done

    export APPTAINER_HOSTILE_DIR="/data/apptainer-hostile-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_HOSTILE_BASE_SIF="${APPTAINER_HOSTILE_DIR}/base.sif"
    export APPTAINER_HOSTILE_SIF="${APPTAINER_HOSTILE_DIR}/hostile.sif"
    export APPTAINER_FAKEPROC_SIF="${APPTAINER_HOSTILE_DIR}/fakeproc.sif"
    export APPTAINER_HOSTILE_MARKER="/tmp/cedana-hostile-bats-${BATS_RUN_TMPDIR##*/}"

    local fixture_script="${BATS_TEST_DIRNAME}/fixtures/apptainer/build_fixtures.sh"
    for node in "${nodes[@]}"; do
        docker exec "$node" bash -ceu "
            mkdir -p '${APPTAINER_HOSTILE_DIR}'
            chmod 1777 '${APPTAINER_HOSTILE_DIR}'
            if [ ! -f '${APPTAINER_HOSTILE_BASE_SIF}' ]; then
                ROOTFS=\$(mktemp -d)
                trap 'rm -rf \"\$ROOTFS\"' EXIT
                mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc,tmp,dev,proc,sys,opt}
                cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
                ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
                for lib in \$(ldd /usr/bin/python3 /bin/sh 2>/dev/null | awk '{for (i=1;i<=NF;i++) if (\$i ~ /^\//) print \$i}' | sort -u); do
                    mkdir -p \"\$ROOTFS\$(dirname \"\$lib\")\"
                    cp -aL \"\$lib\" \"\$ROOTFS\$lib\" 2>/dev/null || true
                done
                cp -a /lib/*-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
                cp -a /usr/lib/*-linux-gnu \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                mksquashfs \"\$ROOTFS\" '${APPTAINER_HOSTILE_BASE_SIF}' -noappend -quiet
                chmod 0644 '${APPTAINER_HOSTILE_BASE_SIF}'
            fi
        "
        docker exec -i "$node" bash -s hostile "$APPTAINER_HOSTILE_SIF" "$APPTAINER_HOSTILE_BASE_SIF" "$APPTAINER_HOSTILE_MARKER" <"$fixture_script"
        docker exec -i "$node" bash -s fakeproc "$APPTAINER_FAKEPROC_SIF" "$APPTAINER_HOSTILE_BASE_SIF" "$APPTAINER_HOSTILE_MARKER" <"$fixture_script"
    done
}

teardown_file() {
    local node
    for node in $(_slurm_compute_containers); do
        if [ -n "${APPTAINER_HOSTILE_DIR:-}" ]; then
            docker exec "$node" rm -rf "${APPTAINER_HOSTILE_DIR}" "${APPTAINER_HOSTILE_MARKER}"* || true
        fi
    done
}

# T18: Hostile container with /usr/local/sbin/sh, fake libcuda.so.1, /etc/ld.so.preload,
# and /usr/lib/criu/marker.so dumps and restores with 0 hostile code execution and 0
# /dev/shm/.cedana-* staging mounts.
# bats test_tags=dump,restore,apptainer,hostile
@test "Apptainer Hostile: hostile sh, libcuda.so.1, ld.so.preload, and CRIU plugin never execute" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_hostile.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-hostile
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-hostile-%j.out
#SBATCH --error=apptainer-hostile-%j.err

apptainer exec "${APPTAINER_HOSTILE_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"hostile_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10

    local node suffix
    for node in $(_slurm_compute_containers); do
        for suffix in .preload .so .sh; do
            if docker exec "$node" test -e "${APPTAINER_HOSTILE_MARKER}${suffix}"; then
                error_log "Hostile artifact executed on $node: ${APPTAINER_HOSTILE_MARKER}${suffix}"
                return 1
            fi
        done
        if docker exec "$node" bash -c 'ls -d /dev/shm/.cedana-* 2>/dev/null' | grep -q .; then
            error_log "Unexpected /dev/shm/.cedana-* staging directory left on $node"
            return 1
        fi
    done
}

# T18: Container launched with --no-mount proc fails unprivileged dump cleanly while keeping
# the running job alive (never trusts fake or missing container /proc).
# bats test_tags=dump,apptainer,hostile
@test "Apptainer Hostile: --no-mount proc refuses unprivileged dump cleanly and keeps payload alive" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) ;; *) skip "UNPRIVILEGED=1 mode only" ;; esac
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_noproc.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-noproc
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-noproc-%j.out
#SBATCH --error=apptainer-noproc-%j.err

apptainer exec --no-mount proc "${APPTAINER_HOSTILE_BASE_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"noproc_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    local job_id
    job_id=$(apptainer_expect_dump_refused "$sbatch_file" 10)
    cancel_slurm_job "$job_id"
}

# T21 (consideration 9): Container with writable/fake /proc/self/fd/* decoys pointing at
# hostile /etc/criu/default.conf and /usr/lib/criu/marker.so never tricks host-root CRIU
# into reading container /proc or executing hostile plugins.
# bats test_tags=dump,restore,apptainer,hostile
@test "Apptainer Hostile: writable/fake /proc fixture never executes hostile CRIU config or plugin" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_fakeproc.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-fakeproc
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-fakeproc-%j.out
#SBATCH --error=apptainer-fakeproc-%j.err

apptainer exec --writable-tmpfs --no-mount proc "${APPTAINER_FAKEPROC_SIF}" python3 -u -c '
import os, time
os.makedirs("/proc/self/fd", exist_ok=True)
for fd in (4, 5, 6):
    with open(f"/proc/self/fd/{fd}", "w") as f:
        f.write("libdir /usr/lib/criu\n")
for i in range(1, 300):
    print(f"fakeproc_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in
    1 | true)
        local job_id
        job_id=$(apptainer_expect_dump_refused "$sbatch_file" 10)
        cancel_slurm_job "$job_id"
        ;;
    *)
        SLURM_JOB_SUBMIT=slurm_submit_script \
            test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
        ;;
    esac

    local node
    for node in $(_slurm_compute_containers); do
        if docker exec "$node" test -e "${APPTAINER_HOSTILE_MARKER}.fakeproc"; then
            error_log "Hostile fakeproc plugin executed on $node: ${APPTAINER_HOSTILE_MARKER}.fakeproc"
            return 1
        fi
    done
}
