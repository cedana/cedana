#!/usr/bin/env bats

# bats file_tags=slurm,apptainer

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator

setup_file() {
    # Skip cleanly if apptainer is not installed on the compute nodes.
    local node
    node="$(_slurm_compute_containers | head -n 1)"
    if [ -z "$node" ] || ! docker exec "$node" command -v apptainer >/dev/null 2>&1; then
        skip "apptainer is not installed on SLURM compute nodes"
    fi

    # Build a minimal local .sif image shared across tests on the cluster shared filesystem.
    export APPTAINER_TEST_DIR="/data/apptainer-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_TEST_SIF="${APPTAINER_TEST_DIR}/python3.sif"
    docker exec "$node" bash -ceu "
        mkdir -p '${APPTAINER_TEST_DIR}'
        if [ ! -f '${APPTAINER_TEST_SIF}' ]; then
            ROOTFS=\$(mktemp -d)
            trap 'rm -rf \"\$ROOTFS\"' EXIT
            mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc,tmp,dev,proc,sys,scratch,opt}
            cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
            ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
            cp -a /lib/x86_64-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
            cp -aL /lib64/ld-linux-x86-64.so.2 \"\$ROOTFS/lib64/\" 2>/dev/null || true
            cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
            mksquashfs \"\$ROOTFS\" '${APPTAINER_TEST_SIF}' -noappend -quiet
            chmod 0644 '${APPTAINER_TEST_SIF}'
        fi
    "
}

teardown_file() {
    local node
    node="$(_slurm_compute_containers | head -n 1)"
    if [ -n "$node" ] && [ -n "${APPTAINER_TEST_DIR:-}" ]; then
        docker exec "$node" rm -rf "${APPTAINER_TEST_DIR}" || true
    fi
}

# bats test_tags=dump,restore,apptainer
@test "Apptainer: Dump/Restore with --bind and PATH module mutation" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_bind.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_bind
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_TEST_DIR}/bind_%j.out

# Simulate module load apptainer mutating PATH mid-script
export PATH="/usr/bin:\$PATH"
mkdir -p "${APPTAINER_TEST_DIR}/scratch"

apptainer exec --bind "${APPTAINER_TEST_DIR}/scratch:/scratch" "${APPTAINER_TEST_SIF}" \
    python3 -u -c '
import os, time
with open("/scratch/progress.txt", "a") as f:
    for i in range(1, 25):
        print(f"tick={i}", flush=True)
        f.write(f"{i}\n")
        f.flush()
        time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer
@test "Apptainer: Dump/Restore with --contain preserves private /tmp and /dev/shm" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_contain.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_contain
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_TEST_DIR}/contain_%j.out

apptainer exec --contain "${APPTAINER_TEST_SIF}" \
    python3 -u -c '
import time
ft = open("/tmp/marker.txt", "w+")
fs = open("/dev/shm/marker.txt", "w+")
ft.write("tmp-ok:")
fs.write("shm-ok:")
ft.flush(); fs.flush()
for i in range(1, 25):
    ft.write(f"{i},"); ft.flush()
    fs.write(f"{i},"); fs.flush()
    print(f"contain_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
