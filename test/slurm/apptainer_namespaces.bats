#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,namespaces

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

    export APPTAINER_NS_DIR="/data/apptainer-ns-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_NS_SIF="${APPTAINER_NS_DIR}/python3.sif"
    docker exec "$node" bash -ceu "
        mkdir -p '${APPTAINER_NS_DIR}'
        ROOTFS=\$(mktemp -d)
        trap 'rm -rf \"\$ROOTFS\"' EXIT
        mkdir -p \"\$ROOTFS\"/{bin,usr/bin,usr/lib,lib,lib64,etc,tmp,dev,proc,sys,opt}
        cp -a /usr/bin/python3* /bin/sh \"\$ROOTFS/usr/bin/\" 2>/dev/null || true
        ln -sf /usr/bin/sh \"\$ROOTFS/bin/sh\" 2>/dev/null || true
        cp -a /lib/x86_64-linux-gnu \"\$ROOTFS/lib/\" 2>/dev/null || true
        cp -aL /lib64/ld-linux-x86-64.so.2 \"\$ROOTFS/lib64/\" 2>/dev/null || true
        cp -a /usr/lib/python3* \"\$ROOTFS/usr/lib/\" 2>/dev/null || true
        mksquashfs \"\$ROOTFS\" '${APPTAINER_NS_SIF}' -noappend -quiet
        chmod 0644 '${APPTAINER_NS_SIF}'
    "
}

teardown_file() {
    local node
    node="$(_slurm_compute_containers | head -n 1)"
    if [ -n "$node" ] && [ -n "${APPTAINER_NS_DIR:-}" ]; then
        docker exec "$node" rm -rf "${APPTAINER_NS_DIR}" || true
    fi
}

# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: Dump/Restore with --pid --ipc --uts --hostname --net --network=none" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_full.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_ns
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_NS_DIR}/ns_%j.out

apptainer exec --pid --ipc --uts --hostname sim-node-1 --net --network=none "${APPTAINER_NS_SIF}" \
    python3 -u -c '
import os, socket, time
start_pid = os.getpid()
assert start_pid >= 30, f"expected pid-shim padded NSpid >= 30, got {start_pid}"
assert socket.gethostname() == "sim-node-1", f"unexpected hostname {socket.gethostname()}"
for i in range(1, 25):
    assert os.getpid() == start_pid
    assert socket.gethostname() == "sim-node-1"
    print(f"ns_tick={i}_pid={start_pid}", flush=True)
    time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: Dump/Restore with --containall (-C) and --writable-tmpfs" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_containall_wt.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer_cwt
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=${APPTAINER_NS_DIR}/cwt_%j.out

apptainer exec -C --writable-tmpfs "${APPTAINER_NS_SIF}" \
    python3 -u -c '
import os, time
f = open("/opt/cwt.txt", "w+")
for i in range(1, 25):
    f.write(f"c={i}\n"); f.flush()
    print(f"cwt_tick={i}_pid={os.getpid()}", flush=True)
    time.sleep(1)
'
EOF

    test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
