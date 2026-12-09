#!/usr/bin/env bats

# bats file_tags=slurm,apptainer

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator

setup_file() {
    # Skip cleanly if apptainer is not installed on the compute nodes.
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

    # Build a minimal local .sif image on every compute node and an NFS-shared scratch directory.
    export APPTAINER_TEST_DIR="/data/apptainer-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_TEST_SIF="${APPTAINER_TEST_DIR}/python3.sif"
    export APPTAINER_SHARED_SCRATCH="/usr/local/src/apptainer-bats-${BATS_RUN_TMPDIR##*/}/scratch"

    if [ -n "${SLURM_CONTROLLER_CONTAINER:-}" ]; then
        docker exec "$SLURM_CONTROLLER_CONTAINER" sh -c "mkdir -p '${APPTAINER_SHARED_SCRATCH}' && chmod -R 1777 '/usr/local/src/apptainer-bats-${BATS_RUN_TMPDIR##*/}'"
    fi

    for node in "${nodes[@]}"; do
        docker exec "$node" bash -ceu "
            mkdir -p '${APPTAINER_TEST_DIR}' '${APPTAINER_SHARED_SCRATCH}'
            chmod 1777 '${APPTAINER_TEST_DIR}' '${APPTAINER_SHARED_SCRATCH}' 2>/dev/null || true
            if [ ! -f '${APPTAINER_TEST_SIF}' ]; then
                ROOTFS=\$(mktemp -d)
                trap 'rm -rf \"\$ROOTFS\"' EXIT
                mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc,tmp,dev,proc,sys,scratch,opt}
                cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
                ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
                for lib in \$(ldd /usr/bin/python3 /bin/sh 2>/dev/null | awk '{for (i=1;i<=NF;i++) if (\$i ~ /^\//) print \$i}' | sort -u); do
                    mkdir -p \"\$ROOTFS\$(dirname \"\$lib\")\"
                    cp -aL \"\$lib\" \"\$ROOTFS\$lib\" 2>/dev/null || true
                done
                cp -a /lib/*-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
                cp -a /usr/lib/*-linux-gnu \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                mksquashfs \"\$ROOTFS\" '${APPTAINER_TEST_SIF}' -noappend -quiet
                chmod 0644 '${APPTAINER_TEST_SIF}'
            fi
        "
    done
}

teardown_file() {
    local node
    for node in $(_slurm_compute_containers); do
        if [ -n "${APPTAINER_TEST_DIR:-}" ]; then
            docker exec "$node" rm -rf "${APPTAINER_TEST_DIR}" || true
        fi
    done
    if [ -n "${SLURM_CONTROLLER_CONTAINER:-}" ] && [ -n "${BATS_RUN_TMPDIR:-}" ]; then
        docker exec "$SLURM_CONTROLLER_CONTAINER" rm -rf "/usr/local/src/apptainer-bats-${BATS_RUN_TMPDIR##*/}" || true
    fi
}

# bats test_tags=dump,restore,apptainer
@test "Apptainer: Dump/Restore with --bind and PATH module mutation" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_bind.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-bind
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-bind-%j.out
#SBATCH --error=apptainer-bind-%j.err

# Simulate module load apptainer mutating PATH mid-script
export PATH="/usr/bin:\$PATH"

apptainer exec --bind "${APPTAINER_SHARED_SCRATCH}:/scratch" "${APPTAINER_TEST_SIF}" \
    python3 -u -c '
import time
with open("/scratch/progress.txt", "a") as f:
    for i in range(1, 300):
        print(f"tick={i}", flush=True)
        f.write(f"{i}\n")
        f.flush()
        time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer
@test "Apptainer: Multi-cycle Dump/Restore with --contain preserves private /tmp and /dev/shm" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_contain.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-contain
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-contain-%j.out
#SBATCH --error=apptainer-contain-%j.err

apptainer exec --contain "${APPTAINER_TEST_SIF}" \
    python3 -u -c '
import time
ft = open("/tmp/marker.txt", "w+")
fs = open("/dev/shm/marker.txt", "w+")
ft.write("tmp-ok:")
fs.write("shm-ok:")
ft.flush(); fs.flush()
for i in range(1, 300):
    ft.write(f"{i},"); ft.flush()
    fs.write(f"{i},"); fs.flush()
    print(f"contain_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE_DUMP_RESTORE "$sbatch_file" 10
}
