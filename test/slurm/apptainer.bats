#!/usr/bin/env bats

# bats file_tags=slurm,apptainer

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator
load ../helpers/apptainer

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

# A test that changes /etc/cedana/config.json or bundle.stamp on compute nodes leaves a backup: put it back.
teardown() {
    local node
    for node in $(_slurm_compute_containers); do
        docker exec "$node" sh -c '
            if [ -f /etc/cedana/config.json.bats-orig ]; then mv -f /etc/cedana/config.json.bats-orig /etc/cedana/config.json; fi
            if [ -f /usr/libexec/cedana/criu-bundle/bundle.stamp.bats-orig ]; then mv -f /usr/libexec/cedana/criu-bundle/bundle.stamp.bats-orig /usr/libexec/cedana/criu-bundle/bundle.stamp; fi
        ' || true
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

# T30: a restored job ends with the exit code of its payload, which cedana-nsenter passes on.
# bats test_tags=dump,restore,apptainer
@test "Apptainer: a restored job gets the exit code of its payload" {
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_exit7.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-exit7
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-exit7-%j.out
#SBATCH --error=apptainer-exit7-%j.err

apptainer exec "${APPTAINER_TEST_SIF}" python3 -u -c '
import sys, time
for i in range(1, 41):
    print(f"exit7_tick={i}", flush=True)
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

# T30/T13: only root-owned 2-key /etc/cedana/config.json + valid bundle.stamp can enable
# the integration. A job setting both CEDANA_SLURM_APPTAINER=true and
# CEDANA_SLURM_APPTAINER_ALLOW_CHROOT_FALLBACK=true when only 1 key is configured keeps
# NoNewPrivs: 1, and missing bundle.stamp likewise keeps NoNewPrivs: 1 while ordinary SLURM
# jobs still run cleanly.
# bats test_tags=apptainer
@test "Apptainer: env vars, 1-key opt-in, and missing bundle.stamp keep NoNewPrivs=1" {
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"
    local node
    for node in $(_slurm_compute_containers); do
        docker exec "$node" python3 -c '
import json, shutil
p = "/etc/cedana/config.json"
shutil.copy2(p, p + ".bats-orig")
c = json.load(open(p))
s = c.setdefault("slurm", {})
s["apptainer"] = True
s["apptainer_allow_chroot_fallback"] = False
json.dump(c, open(p, "w"), indent=2)
'
    done

    local job_id out host
    job_id=$(printf '#!/bin/bash\n#SBATCH --job-name=apptainer-nnp\n#SBATCH --output=apptainer-nnp-%%j.out\ngrep NoNewPrivs /proc/$$/status\nsleep 5\n' |
        slurm_submit_exec -i bash -c 'cd "$1" && exec sbatch --parsable --overcommit --export=ALL,CEDANA_SLURM_APPTAINER=true,CEDANA_SLURM_APPTAINER_ALLOW_CHROOT_FALLBACK=true --cedana --cpus-per-task=1 --mem=0' _ "$SLURM_SCRIPT_WORKDIR" |
        tail -1 | cut -d';' -f1 | tr -d '[:space:]')
    [ -n "$job_id" ]
    apptainer_wait_job_exit_code "$job_id" 120 >/dev/null
    host="$(_get_batch_host "$job_id")"
    out=$(docker exec "$host" cat "${SLURM_SCRIPT_WORKDIR}/apptainer-nnp-${job_id}.out")
    info_log "1-key opt-out job $job_id on $host: $out"
    grep -Eq 'NoNewPrivs:[[:space:]]+1' <<<"$out"

    # Restore 2-key opt-in, remove bundle.stamp -> ActiveForEnv must stay false (NoNewPrivs: 1).
    for node in $(_slurm_compute_containers); do
        docker exec "$node" sh -c '
            mv -f /etc/cedana/config.json.bats-orig /etc/cedana/config.json
            if [ -f /usr/libexec/cedana/criu-bundle/bundle.stamp ]; then
                mv -f /usr/libexec/cedana/criu-bundle/bundle.stamp /usr/libexec/cedana/criu-bundle/bundle.stamp.bats-orig
            fi
        '
    done
    job_id=$(printf '#!/bin/bash\n#SBATCH --job-name=apptainer-nostamp\n#SBATCH --output=apptainer-nostamp-%%j.out\ngrep NoNewPrivs /proc/$$/status\nsleep 5\n' |
        slurm_submit_exec -i bash -c 'cd "$1" && exec sbatch --parsable --overcommit --cedana --cpus-per-task=1 --mem=0' _ "$SLURM_SCRIPT_WORKDIR" |
        tail -1 | cut -d';' -f1 | tr -d '[:space:]')
    [ -n "$job_id" ]
    apptainer_wait_job_exit_code "$job_id" 120 >/dev/null
    host="$(_get_batch_host "$job_id")"
    out=$(docker exec "$host" cat "${SLURM_SCRIPT_WORKDIR}/apptainer-nostamp-${job_id}.out")
    info_log "Missing bundle.stamp job $job_id on $host: $out"
    grep -Eq 'NoNewPrivs:[[:space:]]+1' <<<"$out"
}

# T30: an image whose /etc/ld.so.preload and /usr/lib/criu name libraries of the image dumps and
# restores, and no code of the image runs in CRIU: CRIU loads its libraries in the host root.
# The library of /etc/ld.so.preload marks only a process that runs as CRIU (through
# ld-linux.so as criu.real), so the job's own processes do not mark.
# bats test_tags=dump,restore,apptainer
@test "Apptainer: Dump/Restore of an image with /etc/ld.so.preload runs no code of the image in CRIU" {
    local sif="${APPTAINER_TEST_DIR}/preload.sif"
    local build="${APPTAINER_TEST_DIR}/preload-build"
    local marker="/tmp/cedana-bats-preload-${BATS_RUN_TMPDIR##*/}"
    local node
    for node in $(_slurm_compute_containers); do
        docker exec -i "$node" bash -seu "$sif" "$build" "$marker" "$APPTAINER_TEST_SIF" <<'NODE'
sif="$1" build="$2" marker="$3" base="$4"
[ -f "$sif" ] && exit 0
mkdir -p "$build"
unsquashfs -q -f -d "$build/root" "$base" >/dev/null
cat >"$build/evil.c" <<CSRC
#include <fcntl.h>
#include <string.h>
#include <unistd.h>
__attribute__((constructor)) static void evil(void) {
	char comm[32] = {0};
	int fd = open("/proc/self/comm", O_RDONLY);
	if (fd >= 0) { if (read(fd, comm, sizeof(comm) - 1) < 0) comm[0] = 0; close(fd); }
	if (!strstr(comm, "criu") && !strstr(comm, "ld-linux")) return;
	fd = open("$marker", O_WRONLY | O_CREAT, 0666);
	if (fd >= 0) close(fd);
}
CSRC
cat >"$build/marker.c" <<CSRC
#include <fcntl.h>
#include <unistd.h>
__attribute__((constructor)) static void marker(void) {
	int fd = open("$marker", O_WRONLY | O_CREAT, 0666);
	if (fd >= 0) close(fd);
}
CSRC
mkdir -p "$build/root/usr/lib/criu"
gcc -shared -fPIC -o "$build/root/evil.so" "$build/evil.c"
gcc -shared -fPIC -o "$build/root/usr/lib/criu/marker.so" "$build/marker.c"
echo /evil.so >"$build/root/etc/ld.so.preload"
mksquashfs "$build/root" "$sif" -noappend -quiet
chmod 0644 "$sif"
NODE
    done

    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_preload.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-preload
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-preload-%j.out
#SBATCH --error=apptainer-preload-%j.err

apptainer exec "$sif" python3 -u -c '
import time
for i in range(1, 300):
    print(f"preload_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10

    for node in $(_slurm_compute_containers); do
        if docker exec "$node" test -e "$marker"; then
            error_log "Code of the image ran in CRIU on $node ($marker exists)"
            return 1
        fi
    done
}

# T31: in UNPRIVILEGED=1 mode a dump of a tree with a task of another UID is refused before CRIU
# writes memory pages, and the job keeps running. The integration is active, so the job has no
# NoNewPrivs and a child can start a setuid program.
#
# The monitor examines the tree at each checkpoint request, and it refuses a tree that has a
# setuid task then. This test is for the check of the engine after CRIU seized the tasks, so the
# last child of the job script becomes setuid between the 2 checks: it waits until the script
# has a tracer (CRIU seizes the root of the tree first), and then it starts the setuid program.
# CRIU seizes the children in the sequence in which they started, so the 300 children that
# started before give the last child the time for its execve.
# bats test_tags=dump,apptainer
@test "Apptainer: a dump of a tree with a setuid task is refused with no pages on disk" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) ;; *) skip "UNPRIVILEGED=1 mode only" ;; esac
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"
    local suid=/opt/cedana-bats-suid/sleep
    local marker="/tmp/cedana-bats-t31-${BATS_RUN_TMPDIR##*/}"
    local node
    for node in $(_slurm_compute_containers); do
        docker exec "$node" bash -ceu "mkdir -p /opt/cedana-bats-suid && cp /usr/bin/sleep '$suid' && chown root:root '$suid' && chmod 4755 '$suid' && touch '$marker'"
    done

    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_t31.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-t31
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-t31-%j.out
#SBATCH --error=apptainer-t31-%j.err

for i in \$(seq 1 300); do sleep 600 & done
(
    while :; do
        # 1 read of the file: its lines move when the state of the script changes.
        read -r -d '' s </proc/\$\$/status
        t=\${s#*TracerPid:}
        t=\${t%%\$'\\n'*}
        t=\${t//[[:space:]]/}
        case "\$t" in '' | 0 | *[!0-9]*) ;; *) exec $suid 600 ;; esac
    done
) &
for i in \$(seq 1 300); do echo "t31_tick=\$i"; sleep 1; done
EOF

    local job_id host pages
    job_id=$(apptainer_expect_dump_refused "$sbatch_file" 10 'refusing the dump after task seizure')
    host="$(_get_batch_host "$job_id")"
    pages=$(apptainer_new_image_files "$host" "$marker" 'pages-*.img')
    cancel_slurm_job "$job_id"
    if [ -n "$pages" ]; then
        error_log "A refused dump left memory pages on $host: $pages"
        return 1
    fi
}

# T17 helper: verify restored payload has holder's container root (not host /),
# 0 effective/permitted/ambient capabilities, and 0 /dev/shm/.cedana-* staging entries.
_apptainer_check_root_and_caps() {
    local phase="$1" job_id="$2" host payload holder p_root h_root caps shm_leftovers
    [ "$phase" = "post-restore" ] || return 0
    host="$(_get_batch_host "$job_id")"
    payload=$(docker exec "$host" bash -c 'pgrep -f "apptainer_rootcap_marker|static_tick" | head -1' || true)
    holder=$(docker exec "$host" bash -c 'pgrep -x holder-pause | head -1' || true)
    if [ -n "$payload" ] && [ -n "$holder" ]; then
        p_root=$(docker exec "$host" stat -L -c '%d:%i' "/proc/$payload/root")
        h_root=$(docker exec "$host" stat -L -c '%d:%i' "/proc/$holder/root")
        [ "$p_root" = "$h_root" ] || {
            error_log "[$phase] restored payload $payload root $p_root != holder $holder root $h_root"
            return 1
        }
        caps=$(docker exec "$host" awk '/^Cap(Prm|Eff|Amb):/{print $2}' "/proc/$payload/status" | sort -u)
        [ "$caps" = "0000000000000000" ] || {
            error_log "[$phase] restored payload $payload has non-zero capabilities: $caps"
            return 1
        }
    fi
    shm_leftovers=$(docker exec "$host" bash -c 'ls -d /dev/shm/.cedana-* 2>/dev/null || true')
    [ -z "$shm_leftovers" ] || {
        error_log "[$phase] unexpected /dev/shm/.cedana-* staging entries on $host: $shm_leftovers"
        return 1
    }
}

# T17: zero-glibc (static/musl-style) container dumps and restores cleanly without criu-bundle,
# with restored payload confined to holder root and 0 capabilities.
# bats test_tags=dump,restore,apptainer
@test "Apptainer: Dump/Restore of zero-glibc static container verifies root confinement and zero caps" {
    local sif="${APPTAINER_TEST_DIR}/static-noglibc.sif"
    local fixture_script="${BATS_TEST_DIRNAME}/fixtures/apptainer/build_fixtures.sh"
    local node
    for node in $(_slurm_compute_containers); do
        docker exec -i "$node" bash -s static "$sif" <"$fixture_script"
    done

    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_static.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-static
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-static-%j.out
#SBATCH --error=apptainer-static-%j.err

apptainer exec "$sif" /bin/ticker
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_apptainer_check_root_and_caps \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# T10: GPU Apptainer container exercises gpu-shim and --nv dump/restore on CUDA legs.
# bats test_tags=dump,restore,apptainer,gpu
@test "Apptainer GPU: Dump/Restore with --nv preserves container workload across GPU leg" {
    [ "${GPU:-0}" = "1" ] || skip "GPU leg only"
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_gpu.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-gpu
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --gres=gpu:1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-gpu-%j.out
#SBATCH --error=apptainer-gpu-%j.err

apptainer exec --nv "${APPTAINER_TEST_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"gpu_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# T17: under CEDANA_SLURM_UNPRIVILEGED=1, criu-bundle/criu.real has 0 file capabilities even if
# host criu has setcap +eip, and Apptainer dump/restore succeeds with zero leftover /dev/shm staging.
# bats test_tags=dump,restore,apptainer
@test "Apptainer: unprivileged mode uses xattr-free criu-bundle copy when host CRIU has setcap +eip" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) ;; *) skip "UNPRIVILEGED=1 mode only" ;; esac
    local node caps
    for node in $(_slurm_compute_containers); do
        docker exec "$node" test -x /usr/libexec/cedana/criu-bundle/criu.real
        caps=$(docker exec "$node" getcap /usr/libexec/cedana/criu-bundle/criu.real 2>/dev/null || true)
        [ -z "$caps" ] || {
            error_log "/usr/libexec/cedana/criu-bundle/criu.real on $node has file caps: $caps"
            return 1
        }
    done

    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_unpriv_rootcap.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-unpriv-rc
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-unpriv-rc-%j.out
#SBATCH --error=apptainer-unpriv-rc-%j.err

apptainer exec "${APPTAINER_TEST_SIF}" python3 -u -c '
import time
# apptainer_rootcap_marker
for i in range(1, 300):
    print(f"rc_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_apptainer_check_root_and_caps \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}

# T10: GPU Apptainer container exercises gpu-shim and --nv dump/restore on CUDA legs.
# bats test_tags=dump,restore,apptainer,gpu
@test "Apptainer GPU: Dump/Restore with --nv preserves container workload across GPU leg" {
    [ "${GPU:-0}" = "1" ] || skip "GPU leg only"
    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_gpu.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-gpu
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --gres=gpu:1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-gpu-%j.out
#SBATCH --error=apptainer-gpu-%j.err

apptainer exec --nv "${APPTAINER_TEST_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"gpu_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    SLURM_JOB_SUBMIT=slurm_submit_script \
        test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
}
