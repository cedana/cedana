#!/usr/bin/env bats

# bats file_tags=k8s,kubernetes,declarative

load ../helpers/utils
load ../helpers/daemon
load ../helpers/k8s
load ../helpers/helm
load ../helpers/spoke

# Declarative restore: a new pod on the cedana runtime that names a checkpoint (the
# cedana.ai/checkpoint annotation) starts from the newest checkpoint of that name in its
# namespace. A checkpoint of such a pod takes that name.

CHECKPOINTED_AT=10

labelled_pod_spec() {
    local name="$1"
    local label="$2"

    local spec
    spec=/tmp/pod-${name}-$(unix_nano).yaml
    cat >"$spec" <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: "$name"
  namespace: "$NAMESPACE"
  labels:
    app: "$name"
    cedana-e2e-test: "$TEST_ID"
  annotations:
    cedana.ai/checkpoint: "$label"
spec:
  runtimeClassName: cedana
  containers:
  - name: counter
    image: alpine:latest
    command: ["/bin/sh", "-c"]
    args:
      - |
        trap 'exit 0' TERM INT
        i=0
        while true; do echo "COUNT \$i"; i=\$((i+1)); sleep 1; done
EOF
    echo "$spec"
}

deploy_counting_pod() {
    local spec="$1"
    local name="$2"

    kubectl apply -f "$spec"
    validate_pod "$name" 120
    wait_for_log_trigger "$name" "COUNT $CHECKPOINTED_AT" 120
}

wait_for_checkpoint() {
    local operation_id="$1"

    poll_operation "$operation_id" "checkpoint" 180
}

assert_restored() {
    local name="$1"

    validate_pod "$name" 180
    wait_for_log_trigger "$name" "COUNT" 60

    local first
    first=$(first_count "$name")
    if [ -z "$first" ] || [ "$first" -lt "$CHECKPOINTED_AT" ]; then
        error_log "pod $name cold-started (first count '${first:-none}', expected >= $CHECKPOINTED_AT): its checkpoint was not restored"
        kubectl logs "$name" -n "$NAMESPACE" --tail=20 2>/dev/null || true
        return 1
    fi
    debug_log "pod $name restored at count $first"

    # The spoke records it as a restore the pod asked for itself
    local restore_id trigger
    restore_id=$(kubectl get pod "$name" -n "$NAMESPACE" -o jsonpath='{.metadata.annotations.cedana\.ai/operation}')
    poll_operation "$restore_id" "restore" 60
    trigger=$(spoke_api GET "operations/$restore_id" | jq -r '.trigger')
    if [ "$trigger" != "TRIGGER_DECLARATIVE" ]; then
        error_log "restore $restore_id of pod $name has trigger '$trigger', expected TRIGGER_DECLARATIVE"
        return 1
    fi
}

setup() {
    TEST_ID=$(unix_nano)
}

teardown() {
    delete_pods_or_force "$NAMESPACE" 60 "cedana-e2e-test=$TEST_ID"
}

# bats test_tags=restore,declarative
@test "Restore: cedana.ai/checkpoint restores a pod recreated under the same name" {
    local id label name spec operation_id
    id=$TEST_ID
    label="e2e-same-name-$id"
    name="decl-same-$id"
    spec=$(labelled_pod_spec "$name" "$label")

    deploy_counting_pod "$spec" "$name"
    operation_id=$(checkpoint_pod "$name")
    wait_for_checkpoint "$operation_id"

    kubectl delete pod "$name" -n "$NAMESPACE" --wait=true --timeout=120s
    kubectl apply -f "$spec"

    assert_restored "$name"
}

@test "Restore: cedana.ai/checkpoint restores a pod created under another name" {
    local id label source replica operation_id
    id=$TEST_ID
    label="e2e-by-name-$id"
    source="decl-src-$id"
    replica="decl-replica-$id"

    deploy_counting_pod "$(labelled_pod_spec "$source" "$label")" "$source"
    operation_id=$(checkpoint_pod "$source")
    wait_for_checkpoint "$operation_id"

    kubectl delete pod "$source" -n "$NAMESPACE" --wait=true --timeout=120s
    kubectl apply -f "$(labelled_pod_spec "$replica" "$label")"

    assert_restored "$replica"
}

# bats test_tags=restore,declarative,scaleup
@test "Restore: cedana.ai/checkpoint restores a new replica while the source pod is still running" {

    local id label source replica operation_id
    id=$TEST_ID
    label="e2e-scale-up-$id"
    source="decl-scale-src-$id"
    replica="decl-scale-replica-$id"

    deploy_counting_pod "$(labelled_pod_spec "$source" "$label")" "$source"
    operation_id=$(checkpoint_pod "$source")
    wait_for_checkpoint "$operation_id"

    kubectl apply -f "$(labelled_pod_spec "$replica" "$label")"

    assert_restored "$replica"
    validate_pod "$source" 30
}

# bats test_tags=restore,declarative,security
@test "Restore: a pod that points itself at a checkpoint starts fresh" {
    local id source thief path operation_id
    id=$TEST_ID
    source="decl-owner-$id"
    thief="decl-thief-$id"

    deploy_counting_pod "$(labelled_pod_spec "$source" "e2e-owned-$id")" "$source"
    operation_id=$(checkpoint_pod "$source")
    wait_for_checkpoint "$operation_id"
    path=$(spoke_api GET "checkpoints/$(spoke_api GET "operations/$operation_id" | jq -er .checkpointId)" | jq -er '.tasks[0].path')

    # What the spoke would have set, without the spoke's signature: it could name anyone's checkpoint
    kubectl create --dry-run=client -o json -f "$(labelled_pod_spec "$thief" "")" |
        jq --arg path "$path" --arg op "$operation_id" 'del(.metadata.annotations)
            | .spec.containers[0].env = [{name: "CEDANA_CHECKPOINT_PATH", value: $path}, {name: "CEDANA_OPERATION", value: $op}]' |
        kubectl apply -f -
    validate_pod "$thief" 180
    wait_for_log_trigger "$thief" "COUNT" 60
    [ "$(first_count "$thief")" = 0 ]
}
