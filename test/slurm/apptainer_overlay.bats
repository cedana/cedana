#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,overlay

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

# Points the launch record of job <id> on its batch host at the directory of another user.
_ovl_forge_record() {
    local job_id="$1" host
    host="$(_get_batch_host "$job_id")"
    docker exec -i "$host" python3 - "$job_id" "$OVL_OTHER_DIR" <<'PY'
import glob, json, sys
job, other = sys.argv[1], sys.argv[2]
paths = glob.glob(f"/tmp/cedana-apptainer-{job}-*.json")
if not paths:
    sys.exit(f"no launch record for job {job}")
for p in paths:
    with open(p, "r+") as f:  # r+ keeps the owner and the mode of the job user's file
        rec = json.load(f)
        args = rec["container_args"]
        i = args.index("--overlay")
        args[i + 1] = other
        f.seek(0)
        f.truncate()
        json.dump(rec, f)
PY
}

# T13: in root mode, a job that changes its launch record to name the --overlay directory of
# another user gets a refused dump, keeps running, and no image file has a byte of that
# directory: the engine reads the record's paths with the credentials of the job.
# bats test_tags=dump,apptainer,overlay
@test "Apptainer Overlay: a launch record that names another user's --overlay directory is refused" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) skip "root mode only" ;; esac
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"
    export OVL_OTHER_DIR="/var/lib/cedana-bats-other-${BATS_RUN_TMPDIR##*/}/ovl"
    local marker="/tmp/cedana-bats-t13-${BATS_RUN_TMPDIR##*/}" node
    for node in $(_slurm_compute_containers); do
        docker exec "$node" bash -ceu "
            mkdir -p '$OVL_OTHER_DIR/upper' '$OVL_OTHER_DIR/work'
            echo cedana-bats-secret-of-root >'$OVL_OTHER_DIR/upper/secret'
            chmod 0700 '$(dirname "$OVL_OTHER_DIR")' '$OVL_OTHER_DIR'
            touch '$marker'
        "
    done

    local sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ovl_forged.sbatch"
    cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ovl-forged
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ovl-forged-%j.out
#SBATCH --error=apptainer-ovl-forged-%j.err

OVDIR="${APPTAINER_OVL_DIR}/forged_\${SLURM_JOB_ID}"
mkdir -p "\$OVDIR/upper" "\$OVDIR/work"
apptainer exec --overlay "\$OVDIR" "${APPTAINER_OVL_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"forged_tick={i}", flush=True)
    time.sleep(1)
'
EOF

    local job_id host leaked
    job_id=$(APPTAINER_PRE_DUMP_HOOK=_ovl_forge_record apptainer_expect_dump_refused "$sbatch_file" 10)
    host="$(_get_batch_host "$job_id")"
    cancel_slurm_job "$job_id"
    leaked=$(docker exec "$host" bash -c '
        find / -xdev \( -path /proc -o -path /sys -o -path "$2" \) -prune -o -type f -newer "$1" \
            \( -name "rw-layer-*.img" -o -name "pages-*.img" \) -print0 2>/dev/null |
            xargs -0 -r grep -l cedana-bats-secret-of-root' _ "$marker" "$OVL_OTHER_DIR" || true)
    if [ -n "$leaked" ]; then
        error_log "Image files hold data of the other user's directory: $leaked"
        return 1
    fi
}

# SLURM_JOB_CHECK for T13: after the restore, each rw-layer file written since the test began
# belongs to the job user.
_ovl_check_owner() {
    local phase="$1" job_id="$2" host want files bad
    [ "$phase" = post-restore ] || return 0
    host="$(_get_batch_host "$job_id")"
    want=$(docker exec "$host" id -u "$SLURM_SUBMIT_USER")
    files=$(apptainer_new_image_files "$host" "$OVL_OWNER_MARKER" 'rw-layer-*.img')
    if [ -z "$files" ]; then
        info_log "[$phase] no rw-layer file on $host to examine (the checkpoint may be stored elsewhere)"
        return 0
    fi
    bad=$(docker exec "$host" bash -c 'for f in "$@"; do [ "$(stat -c %u "$f")" = "$0" ] || echo "$f $(stat -c %u:%g "$f")"; done' "$want" $files)
    [ -z "$bad" ] || {
        error_log "[$phase] rw-layer files not owned by uid $want: $bad"
        return 1
    }
}

# T13: in root mode, a --writable-tmpfs job and a --overlay <dir> job dump and restore, and each
# rw-layer file belongs to the job user.
# bats test_tags=dump,restore,apptainer,overlay
@test "Apptainer Overlay: root-mode rw-layer files belong to the job user" {
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) skip "root mode only" ;; esac
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"
    export OVL_OWNER_MARKER="/tmp/cedana-bats-t13-owner-${BATS_RUN_TMPDIR##*/}"
    local node mode flag sbatch_file
    for node in $(_slurm_compute_containers); do
        docker exec "$node" touch "$OVL_OWNER_MARKER"
    done
    for mode in tmpfs dir; do
        if [ "$mode" = tmpfs ]; then
            flag='--writable-tmpfs'
        else
            flag='--overlay "$OVDIR"'
        fi
        sbatch_file="${BATS_TEST_TMPDIR}/apptainer_ovl_owner_${mode}.sbatch"
        cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=apptainer-ovl-owner-${mode}
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=apptainer-ovl-owner-${mode}-%j.out
#SBATCH --error=apptainer-ovl-owner-${mode}-%j.err

OVDIR="${APPTAINER_OVL_DIR}/owner_\${SLURM_JOB_ID}"
mkdir -p "\$OVDIR/upper" "\$OVDIR/work"
apptainer exec ${flag} "${APPTAINER_OVL_SIF}" python3 -u -c '
import time
f = open("/opt/owner_state.txt", "w+")
for i in range(1, 300):
    f.write(f"o={i}\n"); f.flush()
    print(f"owner_tick={i}", flush=True)
    time.sleep(1)
'
EOF
        SLURM_JOB_SUBMIT=slurm_submit_script SLURM_JOB_CHECK=_ovl_check_owner \
            test_slurm_job SUBMIT_DUMP_RESTORE "$sbatch_file" 10
    done
}
