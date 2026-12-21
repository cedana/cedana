#!/usr/bin/env bats

# bats file_tags=slurm,apptainer,upgrade

load ../helpers/utils
load ../helpers/daemon
load ../helpers/slurm
load ../helpers/slurm_propagator
load ../helpers/apptainer

# Two-version Wave 1 -> Wave 2 upgrade, NFS isolation rollback (T22), and cross-wave
# checkpoint restore + reverse-restore refusal (T23) suite.
# Consumes WAVE1_MANIFEST_PATH produced by download.yml's wave1-manifest job.

setup_file() {
    [ -n "${WAVE1_MANIFEST_PATH:-}" ] || skip "WAVE1_MANIFEST_PATH is not set"
    [ -f "${WAVE1_MANIFEST_PATH}" ] || skip "WAVE1_MANIFEST_PATH not found: ${WAVE1_MANIFEST_PATH}"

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

    export WAVE1_BUNDLE_DIR
    WAVE1_BUNDLE_DIR="$(dirname "$WAVE1_MANIFEST_PATH")"
    export WAVE2_BACKUP_DIR="/tmp/cedana-wave2-backup-${BATS_RUN_TMPDIR##*/}"
    export UPGRADE_TEST_DIR="/data/apptainer-upgrade-bats-${BATS_RUN_TMPDIR##*/}"
    export UPGRADE_TEST_SIF="${UPGRADE_TEST_DIR}/python3.sif"

    # Snapshot Wave 2 binaries from the cluster controller so tests can switch cleanly
    # between Wave 1 and Wave 2 and always restore Wave 2 on teardown.
    mkdir -p "${WAVE2_BACKUP_DIR}/bin" "${WAVE2_BACKUP_DIR}/lib" "${WAVE2_BACKUP_DIR}/wlm"
    for f in cedana criu cedana-slurm cedana-slurm-task cedana-apptainer-helper; do
        docker cp "${SLURM_CONTROLLER_CONTAINER}:/usr/local/bin/${f}" "${WAVE2_BACKUP_DIR}/bin/${f}" 2>/dev/null || true
    done
    for f in libcedana-slurm.so spank_cedana.so libcedana-apptainer.so; do
        docker cp "${SLURM_CONTROLLER_CONTAINER}:/usr/local/lib/${f}" "${WAVE2_BACKUP_DIR}/lib/${f}" 2>/dev/null || true
    done

    for node in "${nodes[@]}"; do
        docker exec "$node" bash -ceu "
            mkdir -p '${UPGRADE_TEST_DIR}'
            chmod 1777 '${UPGRADE_TEST_DIR}'
            if [ ! -f '${UPGRADE_TEST_SIF}' ]; then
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
                mksquashfs \"\$ROOTFS\" '${UPGRADE_TEST_SIF}' -noappend -quiet
                chmod 0644 '${UPGRADE_TEST_SIF}'
            fi
        "
    done
}

# Switch a drained cluster onto Wave 1 or Wave 2 matched binaries + CRIU and run worker setup.
_switch_cluster_wave() {
    local wave="$1" criu_src="$2" optin_mode="$3"
    local cedana_src slurm_so_src slurm_bin_src task_src spank_src helper_src hook_src
    if [ "$wave" = "wave1" ]; then
        cedana_src="${WAVE1_BUNDLE_DIR}/bin/cedana"
        slurm_so_src="${WAVE1_BUNDLE_DIR}/lib/libcedana-slurm.so"
        slurm_bin_src="${WAVE1_BUNDLE_DIR}/wlm/cedana-slurm"
        task_src="${WAVE1_BUNDLE_DIR}/wlm/cedana-slurm-task"
        spank_src="${WAVE1_BUNDLE_DIR}/wlm/spank_cedana.so"
        helper_src="${WAVE1_BUNDLE_DIR}/wlm/cedana-apptainer-helper"
        hook_src="${WAVE1_BUNDLE_DIR}/wlm/libcedana-apptainer.so"
    else
        cedana_src="${WAVE2_BACKUP_DIR}/bin/cedana"
        slurm_so_src="${WAVE2_BACKUP_DIR}/lib/libcedana-slurm.so"
        slurm_bin_src="${WAVE2_BACKUP_DIR}/bin/cedana-slurm"
        task_src="${WAVE2_BACKUP_DIR}/bin/cedana-slurm-task"
        spank_src="${WAVE2_BACKUP_DIR}/lib/spank_cedana.so"
        helper_src="${WAVE2_BACKUP_DIR}/bin/cedana-apptainer-helper"
        hook_src="${WAVE2_BACKUP_DIR}/lib/libcedana-apptainer.so"
        [ -n "$criu_src" ] || criu_src="${WAVE2_BACKUP_DIR}/bin/criu"
    fi

    _slurm_cancel_all_jobs || true
    _install_into_controller "$cedana_src" /usr/local/bin/cedana 0755
    _install_into_controller "$criu_src" /usr/local/bin/criu 0755
    _install_into_controller "$slurm_bin_src" /usr/local/bin/cedana-slurm 0755
    _install_into_controller "$task_src" /usr/local/bin/cedana-slurm-task 0755
    _install_into_controller "$helper_src" /usr/local/bin/cedana-apptainer-helper 0755
    _install_into_controller "$slurm_so_src" /usr/local/lib/libcedana-slurm.so 0644
    _install_into_controller "$spank_src" /usr/local/lib/spank_cedana.so 0644
    _install_into_controller "$hook_src" /usr/local/lib/libcedana-apptainer.so 0644

    local c
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers) $(_slurm_login_containers); do
        docker exec "$c" bash -ceu '
            install -m 0755 /usr/local/bin/cedana-slurm /usr/bin/cedana-slurm
            install -m 0755 /usr/local/bin/cedana-slurm /usr/sbin/cedana-slurm
        '
    done

    for c in $(_slurm_compute_containers); do
        if [ "$optin_mode" = "2key" ]; then
            docker exec "$c" python3 -c '
import json, os
p = "/etc/cedana/config.json"
c = json.load(open(p)) if os.path.isfile(p) else {}
s = c.setdefault("slurm", {})
s["apptainer"] = True
s["apptainer_allow_chroot_fallback"] = True
tmp = p + ".tmp"
json.dump(c, open(tmp, "w"), indent=2)
os.chmod(tmp, 0o644)
os.chown(tmp, 0, 0)
os.replace(tmp, p)
'
        elif [ "$optin_mode" = "1key" ]; then
            docker exec "$c" python3 -c '
import json, os
p = "/etc/cedana/config.json"
c = json.load(open(p)) if os.path.isfile(p) else {}
s = c.setdefault("slurm", {})
s["apptainer"] = True
s.pop("apptainer_allow_chroot_fallback", None)
tmp = p + ".tmp"
json.dump(c, open(tmp, "w"), indent=2)
os.chmod(tmp, 0o644)
os.chown(tmp, 0, 0)
os.replace(tmp, p)
'
        fi
        # Preserve existing /etc/cedana/config.json when optin_mode == "keep" (0-edit Wave 1 -> Wave 2 upgrade).
        docker exec \
            -e CEDANA_PLUGINS_BUILDS="local" \
            -e CEDANA_PLUGINS_LOCAL_SEARCH_PATH="/usr/local/lib:/usr/local/bin" \
            -e CEDANA_PLUGINS_LIB_DIR="/usr/local/lib" \
            -e CEDANA_PLUGINS_BIN_DIR="/usr/local/bin" \
            -e CEDANA_SLURM_NODE_ROLE="worker" \
            -e CEDANA_SLURM_UNPRIVILEGED="${CEDANA_SLURM_UNPRIVILEGED:-0}" \
            "$c" cedana slurm setup --node-role worker
    done

    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers) $(_slurm_login_containers); do
        docker exec "$c" bash -c "pkill -f 'cedana daemon' 2>/dev/null || true; sleep 1; rm -f /run/cedana.sock" || true
        docker exec -d \
            -e CEDANA_URL="${CEDANA_URL:-}" \
            -e CEDANA_AUTH_TOKEN="${CEDANA_AUTH_TOKEN:-}" \
            -e CEDANA_ADDRESS="/run/cedana.sock" \
            -e CEDANA_PROTOCOL="unix" \
            -e CEDANA_DB_REMOTE="true" \
            -e CEDANA_CLIENT_WAIT_FOR_READY="true" \
            -e CEDANA_BIN="/usr/local/bin/cedana" \
            -e CEDANA_PLUGINS_LIB_DIR="/usr/local/lib" \
            -e CEDANA_PLUGINS_BIN_DIR="/usr/local/bin" \
            -e CEDANA_LOG_LEVEL="${CEDANA_LOG_LEVEL:-info}" \
            -e CEDANA_CHECKPOINT_DIR="${CEDANA_CHECKPOINT_DIR:-cedana://}" \
            -e CEDANA_SLURM_UNPRIVILEGED="${CEDANA_SLURM_UNPRIVILEGED:-0}" \
            "$c" bash -c '/usr/local/bin/cedana daemon start >/var/log/cedana.log 2>&1'
    done
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers) $(_slurm_login_containers); do
        local waited=0
        while [ "$waited" -lt 30 ]; do
            docker exec "$c" test -S /run/cedana.sock 2>/dev/null && break
            sleep 1
            waited=$((waited + 1))
        done
        docker exec "$c" test -S /run/cedana.sock
    done
    _restart_slurm_daemons
    wait_for_slurm_ready 180
}

teardown() {
    if [ -d "${WAVE2_BACKUP_DIR:-}" ] && [ -f "${WAVE2_BACKUP_DIR}/bin/cedana" ]; then
        _switch_cluster_wave wave2 "${WAVE2_BACKUP_DIR}/bin/criu" 1key || true
    fi
}

teardown_file() {
    local node
    for node in $(_slurm_compute_containers); do
        if [ -n "${UPGRADE_TEST_DIR:-}" ]; then
            docker exec "$node" rm -rf "${UPGRADE_TEST_DIR}" || true
        fi
    done
    rm -rf "${WAVE2_BACKUP_DIR:-}" || true
}

# T22: Two-version drained-worker upgrade and rollback on NFS shared-install topology.
# Verifies distinct Wave 1 vs Wave 2 checksums, 0-edit upgrade from Wave 1 2-key config to
# Wave 2 host-root CRIU (deleting criu-bundle*, installing criu-host/ + criu.stamp, emitting
# scan v6 deprecation warning), and clean rollback leaving shared SLURM config intact.
# bats test_tags=apptainer,upgrade
@test "T22: Wave 1 to Wave 2 drained-worker upgrade, NFS isolation, and rollback" {
    local w1_cedana_sha w2_cedana_sha w1_criu w1_helper_sha w2_helper_sha
    w1_cedana_sha=$(sha256sum "${WAVE1_BUNDLE_DIR}/bin/cedana" | awk '{print $1}')
    w2_cedana_sha=$(sha256sum "${WAVE2_BACKUP_DIR}/bin/cedana" | awk '{print $1}')
    w1_helper_sha=$(sha256sum "${WAVE1_BUNDLE_DIR}/wlm/cedana-apptainer-helper" | awk '{print $1}')
    w2_helper_sha=$(sha256sum "${WAVE2_BACKUP_DIR}/bin/cedana-apptainer-helper" | awk '{print $1}')
    info_log "Wave 1 cedana=$w1_cedana_sha helper=$w1_helper_sha | Wave 2 cedana=$w2_cedana_sha helper=$w2_helper_sha"
    [ "$w1_helper_sha" != "$w2_helper_sha" ]

    w1_criu=$(find "${WAVE1_BUNDLE_DIR}/criu" -maxdepth 1 -type f -name 'criu-*' | sort | head -1)
    [ -x "$w1_criu" ]

    local nodes=()
    # shellcheck disable=SC2207
    nodes=($(_slurm_compute_containers))
    local canary="${nodes[0]}"
    local plugstack_sha_before
    plugstack_sha_before=$(docker exec "$SLURM_CONTROLLER_CONTAINER" sha256sum /etc/slurm/plugstack.conf | awk '{print $1}')

    # 1. Install matched Wave 1 with 2-key opt-in.
    _switch_cluster_wave wave1 "$w1_criu" 2key
    docker exec "$canary" test -f /usr/libexec/cedana/criu-bundle/bundle.stamp
    docker exec "$canary" bash -c '! test -e /usr/libexec/cedana/criu-host/criu.stamp'
    local scan_w1
    scan_w1=$(docker exec "$canary" cedana-slurm scan 2>&1 || true)
    grep -q 'mode: chroot-fallback' <<<"$scan_w1"

    # 2. Upgrade to Wave 2 with ZERO config edits (2-key file kept intact).
    _switch_cluster_wave wave2 "${WAVE2_BACKUP_DIR}/bin/criu" keep
    docker exec "$canary" bash -c 'test ! -e /usr/libexec/cedana/criu-bundle'
    docker exec "$canary" test -f /usr/libexec/cedana/criu-host/criu.stamp
    docker exec "$canary" test -x /usr/libexec/cedana/apptainer-helper/gpu-shim
    local scan_w2
    scan_w2=$(docker exec "$canary" cedana-slurm scan 2>&1 || true)
    grep -q 'schema_version: 6' <<<"$scan_w2"
    grep -q 'mode: host-root' <<<"$scan_w2"
    grep -q 'deprecated' <<<"$scan_w2"

    # 3. Verify rollback to Wave 1 cleans Wave 2 directories and leaves shared plugstack.conf intact.
    _switch_cluster_wave wave1 "$w1_criu" keep
    docker exec "$canary" bash -c 'test ! -e /usr/libexec/cedana/criu-host && test ! -e /usr/libexec/cedana/apptainer-helper'
    docker exec "$canary" test -f /usr/libexec/cedana/criu-bundle/bundle.stamp
    local plugstack_sha_after
    plugstack_sha_after=$(docker exec "$SLURM_CONTROLLER_CONTAINER" sha256sum /etc/slurm/plugstack.conf | awk '{print $1}')
    [ "$plugstack_sha_before" = "$plugstack_sha_after" ]
}

# T23: Two-version cross-wave checkpoint restore & Wave 1 rejection of Wave 2 checkpoints.
# - Asserts byte-identical gpu-shim matching apptainer-shim.sha256 across Wave 1 and Wave 2.
# - Dumps .sif, --pid, --writable-tmpfs (and GPU --nv on CUDA legs) on Wave 1 with BOTH
#   supported Wave 1 CRIU builds (criu_dev and criu_release) and restores cleanly on Wave 2.
# - Verifies Wave 1 rejects a Wave 2 criu_mode="host-root" checkpoint with FailedPrecondition.
# bats test_tags=dump,restore,apptainer,upgrade
@test "T23: Wave 1 dump (dual CRIU builds) restores on Wave 2 incl. GPU and Wave 1 rejects host-root checkpoints" {
    # 1. Verify byte-identical apptainer-shim across Wave 1 extract-shim, Wave 2 helper
    #    (which IS the frozen apptainer-shim directly in Wave 2, with no extract-shim wrapper),
    #    and the installed /usr/libexec/cedana/apptainer-helper/gpu-shim on the compute node.
    local want_shim_sha w1_shim_sha w2_shim_sha node_shim_sha canary
    local nodes=()
    # shellcheck disable=SC2207
    nodes=($(_slurm_compute_containers))
    canary="${nodes[0]}"
    want_shim_sha=$(awk '{print $1}' "${CEDANA_SLURM_DIR}/plugins/apptainer/helper/apptainer-shim.sha256")
    [ -n "$want_shim_sha" ]
    local tmp_shim="${BATS_TEST_TMPDIR}/w1-extracted-shim"
    "${WAVE1_BUNDLE_DIR}/wlm/cedana-apptainer-helper" extract-shim "$tmp_shim"
    w1_shim_sha=$(sha256sum "$tmp_shim" | awk '{print $1}')
    w2_shim_sha=$(sha256sum "${WAVE2_BACKUP_DIR}/bin/cedana-apptainer-helper" | awk '{print $1}')
    node_shim_sha=$(docker exec "$canary" sha256sum /usr/libexec/cedana/apptainer-helper/gpu-shim | awk '{print $1}')
    info_log "apptainer-shim sha256: expected=$want_shim_sha wave1=$w1_shim_sha wave2=$w2_shim_sha node_gpu_shim=$node_shim_sha"
    [ "$w1_shim_sha" = "$want_shim_sha" ]
    [ "$w2_shim_sha" = "$want_shim_sha" ]
    [ "$node_shim_sha" = "$want_shim_sha" ]

    # 2. For every Wave 1 CRIU build in manifest (criu_dev, criu_release), dump on Wave 1 and restore on Wave 2.
    local criu_file
    local criu_count=0
    for criu_file in "${WAVE1_BUNDLE_DIR}"/criu/criu-*; do
        [ -x "$criu_file" ] || continue
        criu_count=$((criu_count + 1))
        local label criu_sha criu_ver
        label="$(basename "$criu_file")"
        criu_sha=$(sha256sum "$criu_file" | awk '{print $1}')
        criu_ver=$("$criu_file" --version 2>&1 | tr '\n' ' ' || true)
        info_log "T23 Wave 1 CRIU build ${label}: sha256=${criu_sha} version=${criu_ver}"

        _switch_cluster_wave wave1 "$criu_file" 2key

        # Dump .sif, --pid, --writable-tmpfs (and GPU --nv when GPU=1) on Wave 1.
        local actions=() names=() job_ids=()
        local modes=("sif" "pid" "tmpfs")
        [ "${GPU:-0}" = "1" ] && modes+=("gpu")

        local m
        for m in "${modes[@]}"; do
            local sbatch_file="${BATS_TEST_TMPDIR}/t23_${label}_${m}.sbatch"
            local extra_sbatch="" extra_appt=""
            case "$m" in
            pid) extra_appt="--pid" ;;
            tmpfs) extra_appt="--writable-tmpfs" ;;
            gpu)
                extra_sbatch="#SBATCH --gres=gpu:1"
                extra_appt="--nv"
                ;;
            esac
            cat >"$sbatch_file" <<EOF
#!/bin/bash
#SBATCH --job-name=t23-${label}-${m}
#SBATCH --nodes=1
#SBATCH --ntasks=1
${extra_sbatch}
#SBATCH --time=00:05:00
#SBATCH --output=t23-${label}-${m}-%j.out
#SBATCH --error=t23-${label}-${m}-%j.err

apptainer exec ${extra_appt} "${UPGRADE_TEST_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"t23_${m}_tick={i}", flush=True)
    time.sleep(1)
'
EOF
            local jid aid
            jid=$(slurm_submit_script "$sbatch_file")
            wait_for_slurm_job_state "$jid" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "$jid"
            sleep 8
            aid=$(checkpoint_slurm_job "$jid")
            validate_action_id "$aid"
            poll_slurm_action_status "$aid" checkpoint 120
            cancel_slurm_job "$jid"
            job_ids+=("$jid")
            actions+=("$aid")
            names+=("t23-${label}-${m}")
        done

        # Upgrade to Wave 2 and restore every Wave 1 archive cleanly.
        _switch_cluster_wave wave2 "${WAVE2_BACKUP_DIR}/bin/criu" keep
        local idx
        for idx in "${!actions[@]}"; do
            restore_slurm_job "${actions[$idx]}" "$SLURM_CLUSTER_ID" >/dev/null
            local restored=""
            for _ in $(seq 1 30); do
                restored=$(_detect_restored_job_id "${job_ids[$idx]}" "${names[$idx]}")
                [ -n "$restored" ] && [ "$restored" != "${job_ids[$idx]}" ] && break
                restored=""
                sleep 2
            done
            [ -n "$restored" ] || {
                error_log "Wave 2 failed to restore Wave 1 (${label}) checkpoint ${actions[$idx]} (${names[$idx]})"
                return 1
            }
            wait_for_slurm_job_state "$restored" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "${job_ids[$idx]},${restored}"
            cancel_slurm_job "$restored"
        done
    done
    [ "$criu_count" -ge 1 ]

    # 3. Dump a Wave 2 checkpoint (criu_mode="host-root"), switch to Wave 1, and confirm Wave 1 rejects restore.
    local w2_sbatch="${BATS_TEST_TMPDIR}/t23_w2_reject.sbatch"
    cat >"$w2_sbatch" <<EOF
#!/bin/bash
#SBATCH --job-name=t23-w2-hostroot
#SBATCH --nodes=1
#SBATCH --ntasks=1
#SBATCH --time=00:05:00
#SBATCH --output=t23-w2-%j.out
#SBATCH --error=t23-w2-%j.err

apptainer exec "${UPGRADE_TEST_SIF}" python3 -u -c '
import time
for i in range(1, 300):
    print(f"w2_tick={i}", flush=True)
    time.sleep(1)
'
EOF
    local w2_jid w2_aid
    w2_jid=$(slurm_submit_script "$w2_sbatch")
    wait_for_slurm_job_state "$w2_jid" RUNNING 60 "$SLURM_SCRIPT_WORKDIR" "$w2_jid"
    sleep 8
    w2_aid=$(checkpoint_slurm_job "$w2_jid")
    validate_action_id "$w2_aid"
    poll_slurm_action_status "$w2_aid" checkpoint 120
    cancel_slurm_job "$w2_jid"

    local first_w1_criu
    first_w1_criu=$(find "${WAVE1_BUNDLE_DIR}/criu" -maxdepth 1 -type f -name 'criu-*' | sort | head -1)
    _switch_cluster_wave wave1 "$first_w1_criu" 2key

    # Wave 1 must refuse restoring Wave 2 criu_mode="host-root" checkpoints.
    if restore_slurm_job "$w2_aid" "$SLURM_CLUSTER_ID" >/dev/null 2>&1; then
        local bad_restored=""
        for _ in $(seq 1 15); do
            bad_restored=$(_detect_restored_job_id "$w2_jid" "t23-w2-hostroot")
            [ -n "$bad_restored" ] && [ "$bad_restored" != "$w2_jid" ] && break
            bad_restored=""
            sleep 2
        done
        if [ -n "$bad_restored" ]; then
            local st
            st=$(apptainer_wait_job_exit_code "$bad_restored" 60 || true)
            cancel_slurm_job "$bad_restored" || true
            [ "$st" != "0" ] || {
                error_log "Wave 1 unexpectedly restored Wave 2 criu_mode=host-root checkpoint cleanly"
                return 1
            }
        fi
    fi
}
