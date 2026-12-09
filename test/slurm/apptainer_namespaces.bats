#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,namespaces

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
    done

    export APPTAINER_NS_DIR="/data/apptainer-ns-bats-${BATS_RUN_TMPDIR##*/}"
    export APPTAINER_NS_SIF="${APPTAINER_NS_DIR}/python3.sif"
    for node in "${nodes[@]}"; do
        docker exec "$node" bash -ceu "
            mkdir -p '${APPTAINER_NS_DIR}'
            chmod 1777 '${APPTAINER_NS_DIR}'
            if [ ! -f '${APPTAINER_NS_SIF}' ]; then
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
                mksquashfs \"\$ROOTFS\" '${APPTAINER_NS_SIF}' -noappend -quiet
                chmod 0644 '${APPTAINER_NS_SIF}'
            fi
        "
    done
}

teardown_file() {
    local node
    for node in $(_slurm_compute_containers); do
        if [ -n "${APPTAINER_NS_DIR:-}" ]; then
            docker exec "$node" rm -rf "${APPTAINER_NS_DIR}" || true
        fi
    done
}

# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: Dump/Restore with --pid --ipc --uts --hostname --net --network=none" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_full.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-%j.out
#SBATCH --error=apptainer-ns-%j.err

apptainer exec --pid --ipc --uts --hostname sim-node-1 --net --network=none "${APPTAINER_NS_SIF}" \
    python3 -u -c '
import os, socket, time
start_pid = os.getpid()
assert start_pid >= 15, f"expected pid-shim padded NSpid >= 15, got {start_pid}"
assert socket.gethostname() == "sim-node-1", f"unexpected hostname {socket.gethostname()}"
for i in range(1, 300):
    assert os.getpid() == start_pid
    assert socket.gethostname() == "sim-node-1"
    print(f"ns_tick={i}_pid={start_pid}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: Dump/Restore with --containall (-C) and --writable-tmpfs" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_containall_wt.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-cwt
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-cwt-%j.out
#SBATCH --error=apptainer-cwt-%j.err

apptainer exec -C --writable-tmpfs "${APPTAINER_NS_SIF}" \
    python3 -u -c '
import os, time
f = open("/opt/cwt.txt", "w+")
for i in range(1, 300):
    f.write(f"c={i}\n"); f.flush()
    print(f"cwt_tick={i}_pid={os.getpid()}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
