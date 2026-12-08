#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,overlay

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator

setup_file() {
    local node
    node="$(_slurm_compute_containers | head -n 1)"
    if [ -z "$node" ] || ! docker exec "$node" command -v apptainer >/dev/null 2>&1; then
        skip "apptainer is not installed on SLURM compute nodes"
    fi
    if ! docker exec "$node" command -v fuse-overlayfs >/dev/null 2>&1; then
        skip "fuse-overlayfs is not installed on SLURM compute nodes"
    fi

    export APPTAINER_OVL_DIR="/data/apptainer-ovl-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_OVL_SIF="${APPTAINER_OVL_DIR}/python3.sif"
    docker exec "$node" bash -ceu "
        mkdir -p '${APPTAINER_OVL_DIR}'
        ROOTFS=\$(mktemp -d)
        trap 'rm -rf \"\$ROOTFS\"' EXIT
        mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc/conf.d,tmp,dev,proc,sys,opt}
        echo 'lower-remove-me' > \"\$ROOTFS/etc/to_delete.txt\"
        echo 'lower-old-conf' > \"\$ROOTFS/etc/conf.d/old.cfg\"
        cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
        ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
        cp -a /lib/x86_64-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
        cp -aL /lib64/ld-linux-x86-64.so.2 \"\$ROOTFS/lib64/\" 2>/dev/null || true
        cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
        mksquashfs \"\$ROOTFS\" '${APPTAINER_OVL_SIF}' -noappend -quiet
        chmod 0644 '${APPTAINER_OVL_SIF}'
    "
}

teardown_file() {
    local node
    node="$(_slurm_compute_containers | head -n 1)"
    if [ -n "$node" ] && [ -n "${APPTAINER_OVL_DIR:-}" ]; then
        docker exec "$node" rm -rf "${APPTAINER_OVL_DIR}" || true
    fi
}

# bats test_tags=dump,restore,apptainer,overlay
@test "Apptainer Overlay: Dump/Restore --writable-tmpfs preserves open files, whiteouts, and opaque dirs" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_writable_tmpfs.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_wt
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_OVL_DIR}/wt_%j.out

apptainer exec --writable-tmpfs "${APPTAINER_OVL_SIF}" \
    python3 -u -c '
import os, shutil, time
os.remove("/etc/to_delete.txt")
shutil.rmtree("/etc/conf.d")
os.makedirs("/etc/conf.d")
with open("/etc/conf.d/new.cfg", "w") as f:
    f.write("fresh-opaque\n")
logf = open("/opt/state.log", "w+")
for i in range(1, 25):
    assert not os.path.exists("/etc/to_delete.txt"), "whiteout leaked"
    assert not os.path.exists("/etc/conf.d/old.cfg"), "opaque dir leaked"
    assert os.path.exists("/etc/conf.d/new.cfg"), "new opaque file missing"
    logf.write(f"step={i}\n"); logf.flush()
    print(f"wt_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer,overlay
@test "Apptainer Overlay: Dump/Restore writable --overlay directory" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_overlay_dir.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_ovdir
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_OVL_DIR}/ovdir_%j.out

OVDIR="${APPTAINER_OVL_DIR}/ov_\${SLURM_JOB_ID}"
mkdir -p "\$OVDIR/upper" "\$OVDIR/work"

apptainer exec --overlay "\$OVDIR" "${APPTAINER_OVL_SIF}" \
    python3 -u -c '
import time
f = open("/opt/dir_state.txt", "w+")
for i in range(1, 25):
    f.write(f"d={i}\n"); f.flush()
    print(f"ovdir_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
