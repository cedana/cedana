#!/usr/bin/env bats

# bats file_tags=k8s,kubernetes,lifecycle

# Edge cases of a pod's lifecycle around checkpoint/restore, as customers hit them.
# Each one must end in a real restore or an explicit, timely failure: never a hang,
# and never a silent cold start.

load ../helpers/utils
load ../helpers/daemon
load ../helpers/k8s
load ../helpers/helm
load ../helpers/spoke

CHECKPOINTED_AT=10

# A counter pod. With a grace period, it ignores SIGTERM, so it stays Terminating that long
# after it's deleted. A noisy one writes ~400 KB/s to stdout.
counter_pod_spec() {
    local grace="${1:-}"
    local noisy="${2:-}"

    local name
    name="test-lifecycle-$(unix_nano)"
    local spec=/tmp/pod-${name}.yaml
    local on_term="exit 0"
    if [ -n "$grace" ]; then
        on_term=""
    fi
    local pad="" interval=1
    if [ -n "$noisy" ]; then
        pad='pad=" $(head -c 4000 /dev/zero | tr "\0" x)"'
        interval=0.01
    fi
    cat >"$spec" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: "$name"
  namespace: "$NAMESPACE"
  labels:
    app: "$name"
spec:
  runtimeClassName: cedana
  terminationGracePeriodSeconds: ${grace:-30}
  containers:
  - name: "$name"
    image: alpine:latest
    command: ["/bin/sh", "-c"]
    args:
      - |
        trap '$on_term' TERM
        $pad
        i=0
        while true; do echo "COUNT \$i\${pad:-}"; i=\$((i+1)); sleep $interval; done
EOF
    echo "$spec"
}

# NOTE: these helpers run in $(...), where set -e doesn't apply, so each step fails explicitly

# Deploys the pod, and waits for it to count past CHECKPOINTED_AT. Prints the pod name.
deploy_counter() {
    local spec="$1"
    local name
    kubectl apply -f "$spec" >&2 || return 1
    name=$(get_created_pod "$spec" "$NAMESPACE" 30) || return 1
    validate_pod "$name" 120 >&2 || return 1
    wait_for_log_trigger "$name" "COUNT $CHECKPOINTED_AT" 120 >&2 || return 1
    echo "$name"
}

# Checkpoints the pod, and waits for the checkpoint to finish. Prints the operation ID.
checkpoint_counter() {
    local name="$1"
    local directory="${2:-}"

    local operation_id
    operation_id=$(checkpoint_pod "$name" "$NAMESPACE" "$directory") || return 1
    poll_operation "$operation_id" "checkpoint" 180 >&2 || return 1
    echo "$operation_id"
}

# Starts a restore of the checkpoint, and waits for its pod. Prints the restore ID and pod.
start_restore() {
    local operation_id="$1"
    local original_name="$2"

    local restore_id restored
    restore_id=$(restore_pod "$operation_id") || return 1
    restored=$(wait_for_cmd 120 get_restored_pod "$original_name" "$NAMESPACE") || true
    echo "$restore_id $restored"
}

# Pods this test created (only those: other files' tests run in the same namespace)
TEST_PODS=()

teardown() {
    for pod in "${TEST_PODS[@]}"; do
        kubectl delete pod "$pod" -n "$NAMESPACE" --force --grace-period=0 --wait=false &>/dev/null || true
    done
    if [ -n "${CHECKPOINT_DIR_OVERRIDE:-}" ]; then
        umount -l "$CHECKPOINT_DIR_OVERRIDE" &>/dev/null || true
        rm -rf "$CHECKPOINT_DIR_OVERRIDE"
    fi
}

# A restore that overlaps the source pod's termination must not wait for it, e.g. for
# resources it still holds. Covers a restore hanging until its 10 minute timeout while the
# source pod terminated on the same node (C20).
# bats test_tags=restore
@test "Restore while the source pod is still terminating" {
    local grace=180
    local budget=120 # well within the grace period, so the source is Terminating throughout

    local spec name operation_id
    spec=$(counter_pod_spec "$grace")
    name=$(deploy_counter "$spec")
    TEST_PODS+=("$name")
    operation_id=$(checkpoint_counter "$name")

    kubectl delete pod "$name" -n "$NAMESPACE" --wait=false
    wait_for_cmd 30 "[ -n \"\$(kubectl get pod $name -n $NAMESPACE -o jsonpath='{.metadata.deletionTimestamp}')\" ]"

    local start=$SECONDS
    local restore_id restored out
    out=$(start_restore "$operation_id" "$name")
    read -r restore_id restored <<<"$out"
    if [ -n "$restored" ]; then TEST_PODS+=("$restored"); fi
    [ -n "$restored" ] || {
        error_log "Restored pod for $name did not appear"
        return 1
    }

    validate_pod "$restored" "$budget"
    poll_operation "$restore_id" "restore" "$budget"
    local took=$((SECONDS - start))
    verify_restored_pod "$restored" "$NAMESPACE"

    if [ "$took" -gt "$budget" ]; then
        error_log "Restore took ${took}s while the source pod was terminating (budget ${budget}s)"
        return 1
    fi
    # Otherwise the restore didn't overlap the termination, which is the point
    if ! kubectl get pod "$name" -n "$NAMESPACE" &>/dev/null; then
        error_log "Source pod $name was gone before the restore finished (${took}s), so they didn't overlap"
        return 1
    fi

    local first
    first=$(first_count "$restored")
    if [ -z "$first" ] || [ "$first" -lt "$CHECKPOINTED_AT" ]; then
        error_log "Pod $restored cold-started (first count '${first:-none}', checkpointed at >= $CHECKPOINTED_AT)"
        return 1
    fi
    debug_log "Restored $restored in ${took}s at count $first, while $name was terminating"
}

# A restored process that writes to stdout as it resumes must not block its restore, e.g. on
# a stdout pipe nothing reads yet. Covers restores hanging until kubelet's deadline once
# ~64 KB of output was written before the restore returned.
# bats test_tags=restore
@test "Restore a pod that writes to stdout as it resumes" {
    local budget=120

    local spec name operation_id
    spec=$(counter_pod_spec "" noisy)
    name=$(deploy_counter "$spec")
    TEST_PODS+=("$name")
    operation_id=$(checkpoint_counter "$name")

    kubectl delete pod "$name" -n "$NAMESPACE" --wait=true

    local start=$SECONDS
    local restore_id restored out
    out=$(start_restore "$operation_id" "$name")
    read -r restore_id restored <<<"$out"
    if [ -n "$restored" ]; then TEST_PODS+=("$restored"); fi
    [ -n "$restored" ] || {
        error_log "Restored pod for $name did not appear"
        return 1
    }

    validate_pod "$restored" "$budget"
    poll_operation "$restore_id" "restore" "$budget"
    verify_restored_pod "$restored" "$NAMESPACE"

    local first
    first=$(first_count "$restored")
    if [ -z "$first" ] || [ "$first" -lt "$CHECKPOINTED_AT" ]; then
        error_log "Pod $restored cold-started (first count '${first:-none}', checkpointed at >= $CHECKPOINTED_AT)"
        return 1
    fi
    debug_log "Restored $restored in $((SECONDS - start))s at count $first"
}

# A restore that can't work must say so quickly, instead of retrying or hanging until a
# timeout. Covers C4.
# bats test_tags=restore
@test "Restore of a corrupted checkpoint fails fast" {
    skip "the spoke can't tell a failed restore from a cold start yet: a restore ends as succeeded once its pod runs"
    # The checkpoint must be on this host, to corrupt it
    if [ "$PROVIDER" != "k3s" ] || [[ "$CEDANA_CHECKPOINT_DIR" != /* ]]; then
        skip "needs local checkpoint storage on a K3s node"
    fi
    local budget=90

    CHECKPOINT_DIR_OVERRIDE="$CEDANA_CHECKPOINT_DIR/cedana-lifecycle-$(unix_nano)"
    mkdir -p "$CHECKPOINT_DIR_OVERRIDE"

    local spec name operation_id
    spec=$(counter_pod_spec)
    name=$(deploy_counter "$spec")
    TEST_PODS+=("$name")
    operation_id=$(checkpoint_counter "$name" "$CHECKPOINT_DIR_OVERRIDE")

    # Cut every file of the checkpoint in half
    local files
    files=$(find "$CHECKPOINT_DIR_OVERRIDE" -type f)
    if [ -z "$files" ]; then
        error_log "The checkpoint isn't in the directory it was asked for ($CHECKPOINT_DIR_OVERRIDE)"
        ls -la "$CEDANA_CHECKPOINT_DIR" >&2
        return 1
    fi
    while IFS= read -r file; do
        truncate -s $(($(stat -c %s "$file") / 2)) "$file"
    done <<<"$files"
    debug_log "Corrupted $(wc -l <<<"$files") checkpoint files"

    kubectl delete pod "$name" -n "$NAMESPACE" --wait=true

    local start=$SECONDS
    local restore_id restored out
    out=$(start_restore "$operation_id" "$name")
    read -r restore_id restored <<<"$out"
    if [ -n "$restored" ]; then TEST_PODS+=("$restored"); fi

    local status=""
    while [ $((SECONDS - start)) -lt "$budget" ]; do
        status=$(get_operation_state "$restore_id")
        case "$status" in
            success)
                error_log "Restore $restore_id of a corrupted checkpoint reported success"
                return 1
                ;;
            fallback | error | failed)
                break
                ;;
        esac
        sleep 5
    done
    local took=$((SECONDS - start))

    # The budget counts from the restore request, including the wait for its pod
    case "$status" in
        fallback | error | failed)
            if [ "$took" -gt "$budget" ]; then
                error_log "Restore $restore_id of a corrupted checkpoint failed, but only after ${took}s (budget ${budget}s)"
                return 1
            fi
            ;;
        *)
            error_log "Restore $restore_id of a corrupted checkpoint didn't fail within ${budget}s (status: ${status:-not recorded})"
            [ -n "$restored" ] && kubectl describe pod "$restored" -n "$NAMESPACE" >&2
            return 1
            ;;
    esac
    debug_log "Restore of the corrupted checkpoint ended as '$status' in ${took}s"

    # A fallback cold-starts: the pod must then run from scratch, not from corrupted state
    if [ "$status" = "fallback" ]; then
        [ -n "$restored" ] || {
            error_log "Restore $restore_id fell back, but its pod never appeared"
            return 1
        }
        validate_pod "$restored" 60
        wait_for_log_trigger "$restored" "COUNT" 30
        local first
        first=$(first_count "$restored")
        if [ "${first:-}" != "0" ]; then
            error_log "Pod $restored fell back, but didn't start from scratch (first count '${first:-none}')"
            return 1
        fi
    fi
}

# A dump that fails while the process is frozen must leave it running, and the pod
# deletable, not frozen. Covers C5.
# bats test_tags=dump
@test "A dump that fails leaves the pod running and deletable" {
    # The checkpoint directory is a tmpfs on this host, too small for the dump
    if [ "$PROVIDER" != "k3s" ]; then
        skip "needs to mount the checkpoint directory on a K3s node"
    fi
    # XXX: remove once fixed, this test found it
    if [ "${CEDANA_CHECKPOINT_STREAMS:-0}" -gt 0 ]; then
        skip "known bug: a streamed dump hangs when the image streamer fails (it exits 0 after a write error, and the dump never completes)"
    fi

    # Uncompressed, so CRIU writes its images straight into the full directory while the
    # process is frozen (compressed ones go to a temporary directory first)
    if [ "$CEDANA_CHECKPOINT_COMPRESSION" != "none" ]; then
        skip "needs an uncompressed dump, and the spoke can't set compression per checkpoint yet (CEDANA_CHECKPOINT_COMPRESSION=$CEDANA_CHECKPOINT_COMPRESSION)"
    fi

    CHECKPOINT_DIR_OVERRIDE="/tmp/cedana-lifecycle-$(unix_nano)"
    mkdir -p "$CHECKPOINT_DIR_OVERRIDE"
    mount -t tmpfs -o size=16k tmpfs "$CHECKPOINT_DIR_OVERRIDE"

    local spec name
    spec=$(counter_pod_spec)
    name=$(deploy_counter "$spec")
    TEST_PODS+=("$name")

    local operation_id
    operation_id=$(checkpoint_pod "$name" "$NAMESPACE" "$CHECKPOINT_DIR_OVERRIDE")

    local status="" start=$SECONDS
    while [ $((SECONDS - start)) -lt 120 ]; do
        status=$(get_operation_state "$operation_id")
        case "$status" in OPERATION_STATE_SUCCEEDED | OPERATION_STATE_FAILED) break ;; esac
        sleep 3
    done
    case "$status" in
        OPERATION_STATE_FAILED) ;;
        OPERATION_STATE_SUCCEEDED)
            error_log "A dump into a full directory ($CHECKPOINT_DIR_OVERRIDE, 16k tmpfs) succeeded, so it didn't fail as intended"
            return 1
            ;;
        *)
            error_log "A dump into a full directory didn't fail within 120s (status: ${status:-not recorded})"
            return 1
            ;;
    esac

    # Still running: the count keeps going
    local before after
    before=$(last_count "$name")
    sleep 5
    after=$(last_count "$name")
    if [ -z "$after" ] || [ "$after" -le "${before:-0}" ]; then
        error_log "Pod $name stopped counting after the failed dump (count ${before:-none} -> ${after:-none}): left frozen?"
        return 1
    fi

    # And deletable in its grace period, which a frozen process wouldn't be
    kubectl delete pod "$name" -n "$NAMESPACE" --timeout=60s || {
        error_log "Pod $name could not be deleted after the failed dump"
        return 1
    }
}
