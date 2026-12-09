#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,overlay

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator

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
        if ! docker exec "$node" sh -c 'command -v fuse-overlayfs >/dev/null 2>&1'; then
            skip "fuse-overlayfs is not installed on SLURM compute node $node"
        fi
    done

    export APPTAINER_OVL_DIR="/data/apptainer-ovl-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_OVL_SIF="${APPTAINER_OVL_DIR}/python3.sif"
    for node in "${nodes[@]}"; do
        docker exec "$node" bash -ceu "
            mkdir -p '${APPTAINER_OVL_DIR}'
            chmod 1777 '${APPTAINER_OVL_DIR}'
            if [ ! -f '${APPTAINER_OVL_SIF}' ]; then
                ROOTFS=\$(mktemp -d)
                trap 'rm -rf \"\$ROOTFS\"' EXIT
                mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc/conf.d,tmp,dev,proc,sys,opt}
                echo 'lower-remove-me' > \"\$ROOTFS/etc/to_delete.txt\"
                echo 'lower-old-conf' > \"\$ROOTFS/etc/conf.d/old.cfg\"
                cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
                ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
                for lib in \$(ldd /usr/bin/python3 /bin/sh 2>/dev/null | awk '{for (i=1;i<=NF;i++) if (\$i ~ /^\//) print \$i}' | sort -u); do
                    mkdir -p \"\$ROOTFS\$(dirname \"\$lib\")\"
                    cp -aL \"\$lib\" \"\$ROOTFS\$lib\" 2>/dev/null || true
                done
                cp -a /lib/*-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
                cp -a /usr/lib/*-linux-gnu \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
                mksquashfs \"\$ROOTFS\" '${APPTAINER_OVL_SIF}' -noappend -quiet
                chmod 0644 '${APPTAINER_OVL_SIF}'
            fi
        "
    done
}

teardown_file() {
    local node
    for node in $(_slurm_compute_containers); do
        if [ -n "${APPTAINER_OVL_DIR:-}" ]; then
            docker exec "$node" rm -rf "${APPTAINER_OVL_DIR}" || true
        fi
    done
}

# bats test_tags=dump,restore,apptainer,overlay
@test "Apptainer Overlay: Dump/Restore --writable-tmpfs preserves open files, whiteouts, hardlinks, and opaque dirs" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_writable_tmpfs.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-wt
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-wt-%j.out
#SBATCH --error=apptainer-wt-%j.err

apptainer exec --writable-tmpfs "${APPTAINER_OVL_SIF}" \
    python3 -u -c '
import os, shutil, time
os.remove("/etc/to_delete.txt")
shutil.rmtree("/etc/conf.d")
os.makedirs("/etc/conf.d")
with open("/etc/conf.d/new.cfg", "w") as f:
    f.write("fresh-opaque\n")
with open("/opt/primary.txt", "w") as f:
    f.write("v0")
os.link("/opt/primary.txt", "/opt/linked.txt")
logf = open("/opt/state.log", "w+")
for i in range(1, 300):
    assert not os.path.exists("/etc/to_delete.txt"), "whiteout leaked"
    assert not os.path.exists("/etc/conf.d/old.cfg"), "opaque dir leaked"
    assert os.path.exists("/etc/conf.d/new.cfg"), "new opaque file missing"
    with open("/opt/primary.txt", "w") as f:
        f.write(f"hl={i}")
    with open("/opt/linked.txt") as f:
        assert f.read() == f"hl={i}", "hardlink diverged after restore"
    logf.write(f"step={i}\n"); logf.flush()
    print(f"wt_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer,overlay
@test "Apptainer Overlay: Dump/Restore writable --overlay directory" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_overlay_dir.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ovdir
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ovdir-%j.out
#SBATCH --error=apptainer-ovdir-%j.err

OVDIR="${APPTAINER_OVL_DIR}/ov_\${SLURM_JOB_ID}"
mkdir -p "\$OVDIR/upper" "\$OVDIR/work"

apptainer exec --overlay "\$OVDIR" "${APPTAINER_OVL_SIF}" \
    python3 -u -c '
import time
f = open("/opt/dir_state.txt", "w+")
for i in range(1, 300):
    f.write(f"d={i}\n"); f.flush()
    print(f"ovdir_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
