#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,namespaces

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

# The host PID of the python3 payload of a --pid job on <host>, by the marker in its command line.
_ns_payload_pid() {
    docker exec "$1" bash -c 'for p in $(pgrep -f ns_hostpid_marker); do [ "$(cat /proc/$p/comm 2>/dev/null)" = python3 ] && echo "$p" && break; done'
}

# Prints the PID that the last checkpoint of job <id> used, from the journal of its monitor on
# <host>.
_ns_dumped_pid() {
    docker exec "$1" journalctl -t cedana-slurm-task-monitor --no-pager -o cat 2>/dev/null |
        grep -E "job_id=$2( |$)" | grep -F 'checkpoint started' | tail -1 |
        grep -oE '(^| )pid=[0-9]+' | tail -1 | cut -d= -f2
}

# SLURM_JOB_CHECK for T14: before each dump it records the job, the host PID, and the NSpid of
# the payload. After each restore it expects that the dump of the job before used that host
# PID, that the payload has the same NSpid, and that cedana-nsenter is the parent of the payload.
# The second dump is the dump of a restored payload: CRIU restored it in the PID namespace of
# the holder, so a dump by the PID that CRIU gave would name another process of the host.
_ns_check_host_pid() {
    local phase="$1" job_id="$2" host pid nspid ppid pcomm state="${BATS_TEST_TMPDIR}/nspid"
    local old_job old_host old_pid old_nspid dumped
    host="$(_get_batch_host "$job_id")"
    pid="$(_ns_payload_pid "$host")"
    [ -n "$pid" ] || {
        error_log "[$phase] no python3 payload on $host"
        return 1
    }
    nspid=$(docker exec "$host" awk '/^NSpid/{print $NF}' "/proc/$pid/status")
    case "$phase" in
    pre-dump)
        echo "$job_id $host $pid $nspid" >"$state"
        info_log "[$phase] payload host PID $pid NSpid $nspid"
        ;;
    post-restore)
        read -r old_job old_host old_pid old_nspid <"$state"
        dumped="$(_ns_dumped_pid "$old_host" "$old_job")"
        ppid=$(docker exec "$host" awk '/^PPid/{print $2}' "/proc/$pid/status")
        pcomm=$(docker exec "$host" cat "/proc/$ppid/comm")
        info_log "[$phase] payload host PID $pid NSpid $nspid parent $ppid ($pcomm), the dump of job $old_job used PID ${dumped:-?}"
        [ "$dumped" = "$old_pid" ] || {
            error_log "[$phase] the dump of job $old_job used PID '${dumped}', want the host PID $old_pid of its payload"
            return 1
        }
        [ "$nspid" = "$old_nspid" ] || {
            error_log "[$phase] NSpid $nspid, want $old_nspid"
            return 1
        }
        [ "$pcomm" = cedana-nsenter ] || {
            error_log "[$phase] parent of the restored payload is $pcomm, want cedana-nsenter"
            return 1
        }
        ;;
    esac
}

# T14: a restored --pid payload has its saved NSpid, is a child of cedana-nsenter outside the
# PID namespace of the holder, and can be checkpointed again by its host PID.
# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: a restored --pid payload is a child of cedana-nsenter and dumps again" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_hostpid.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns-hostpid
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-hostpid-%j.out
#SBATCH --error=apptainer-ns-hostpid-%j.err

apptainer exec --pid "${APPTAINER_NS_SIF}" python3 -u -c '
import os, time
# ns_hostpid_marker
for i in range(1, 300):
    print(f"hostpid_tick={i}_pid={os.getpid()}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_ns_check_host_pid \
        test_slurm_job SUBMIT_DUMP_RESTORE_DUMP_RESTORE "$sbatch_file" 10
}

# T14: a restored --pid job ends with the exit code of its payload. The engine waits for the
# host process that cedana-nsenter reported, and cedana-nsenter passes the exit status on.
# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: a restored --pid job gets the exit code of its payload" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_exit7.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns-exit7
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-exit7-%j.out
#SBATCH --error=apptainer-ns-exit7-%j.err

apptainer exec --pid "${APPTAINER_NS_SIF}" python3 -u -c '
import sys, time
for i in range(1, 41):
    print(f"ns_exit7_tick={i}", flush=True)
    time.sleep(1)
sys.exit(7)
'
EOF

    local job_id code
    job_id=$(apptainer_dump_and_restore "$sbatch_file" 10)
    code=$(apptainer_wait_job_exit_code "$job_id" 180)
    cancel_slurm_job "$job_id"
    info_log "Restored job $job_id ended with exit code ${code}"
    [ "$code" = 7 ]
}

# Skips the test unless "apptainer exec <flag>" runs on each compute node as the submit user.
_ns_require_apptainer_flag() {
    apptainer_on_nodes_as_user "apptainer -s exec $1 '${APPTAINER_NS_SIF}' true" ||
        skip "apptainer exec $1 does not run on the compute nodes"
}

# T15: a 1-to-1 --userns container in UNPRIVILEGED=1 mode is refused before CRIU starts, as CRIU
# cannot dump it from outside its user namespace, and the job keeps running. The error must be
# the refusal of the engine ("does not join"): a dump that CRIU fails later does not pass.
# bats test_tags=dump,apptainer,namespaces
@test "Apptainer Namespaces: a --userns container is refused and keeps running" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) ;; *) skip "UNPRIVILEGED=1 mode only" ;; esac
    _ns_require_apptainer_flag --userns
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_userns.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns-userns
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-userns-%j.out
#SBATCH --error=apptainer-ns-userns-%j.err

apptainer exec --userns "${APPTAINER_NS_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"userns_tick={i}", flush=True)
    time.sleep(1)
'
EOF
    local job_id
    job_id=$(apptainer_expect_dump_refused "$sbatch_file" 10 'does not join')
    cancel_slurm_job "$job_id"
}

# T15: a --fakeroot container with a root engine is refused before CRIU starts, and the job keeps
# running. The error must be the refusal of the engine, as in the test before.
# bats test_tags=dump,apptainer,namespaces
@test "Apptainer Namespaces: a --fakeroot container with a root engine is refused and keeps running" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) skip "root mode only" ;; esac
    _ns_require_apptainer_flag --fakeroot
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_fakeroot.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns-fakeroot
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-fakeroot-%j.out
#SBATCH --error=apptainer-ns-fakeroot-%j.err

apptainer exec --fakeroot "${APPTAINER_NS_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"fakeroot_tick={i}", flush=True)
    time.sleep(1)
'
EOF
    local job_id
    job_id=$(apptainer_expect_dump_refused "$sbatch_file" 10 'does not join')
    cancel_slurm_job "$job_id"
}

# T17: a --fakeroot container under UNPRIVILEGED=1 dumps and restores cleanly inside its
# root-mapped user namespace without CAP_SYS_ADMIN in CRIU.
# bats test_tags=dump,restore,apptainer,namespaces
@test "Apptainer Namespaces: a --fakeroot container dumps and restores under UNPRIVILEGED=1" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) ;; *) skip "UNPRIVILEGED=1 mode only" ;; esac
    _ns_require_apptainer_flag --fakeroot
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ns_fakeroot_unpriv.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ns-fakeroot-unpriv
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ns-fakeroot-unpriv-%j.out
#SBATCH --error=apptainer-ns-fakeroot-unpriv-%j.err

apptainer exec --fakeroot "${APPTAINER_NS_SIF}" python3 -u -c '
import os, time
assert os.getuid() == 0, f"expected fakeroot uid 0, got {os.getuid()}"
for i in range(1, 300):
    print(f"fakeroot_unpriv_tick={i}", flush=True)
    time.sleep(1)
'
EOF
    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
