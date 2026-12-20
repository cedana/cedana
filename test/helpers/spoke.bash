#!/usr/bin/env bash

################################
### Cedana Spoke API Helpers ###
################################
#
# The spoke is the Cedana API of the cluster under test: the chart installs it as Service
# cedana-spoke in CEDANA_NAMESPACE. A caller presents a Kubernetes token, which the spoke checks
# against the chart's cedana-viewer/editor/admin ClusterRoles.
#
# setup_spoke_access (called once, by setup_suite) exports what everything else here uses:
#   SPOKE_URL    - the API of this cluster, through a port-forward (the runner may be outside
#                  the cluster network)
#   SPOKE_TOKEN  - the token of a service account bound to cedana-admin

SPOKE_SERVICE=cedana-spoke
SPOKE_ACCOUNT=cedana-e2e
SPOKE_PORT="${SPOKE_PORT:-18090}"

# Creates the service account the tests call the API as, forwards a local port to the spoke,
# and waits for the helper of every node to be connected to it
setup_spoke_access() {
    kubectl create serviceaccount "$SPOKE_ACCOUNT" -n "$NAMESPACE" --dry-run=client -o yaml | kubectl apply -f - >/dev/null || return 1
    kubectl create clusterrolebinding "$SPOKE_ACCOUNT" --clusterrole=cedana-admin \
        --serviceaccount="$NAMESPACE:$SPOKE_ACCOUNT" --dry-run=client -o yaml | kubectl apply -f - >/dev/null || return 1
    SPOKE_TOKEN=$(kubectl create token "$SPOKE_ACCOUNT" -n "$NAMESPACE" --duration=24h) || return 1

    spoke_port_forward &>/tmp/spoke-port-forward.log &
    SPOKE_PORT_FORWARD_PID=$!
    # The API is HTTPS with the spoke's own CA, whose certificate also names localhost.
    # "local" is the name a spoke's own cluster answers to.
    SPOKE_CA=/tmp/spoke-ca.crt
    wait_for_cmd 120 spoke_ca_saved || {
        error_log "The spoke has not published its CA"
        return 1
    }
    SPOKE_URL="https://localhost:$SPOKE_PORT/v1/clusters/local"
    export SPOKE_URL SPOKE_TOKEN SPOKE_CA SPOKE_PORT_FORWARD_PID

    # The helper is Ready before it connects: the spoke's CA takes a while to reach its volume
    wait_for_cmd 300 spoke_nodes_ready || {
        error_log "Not every node's helper is connected to the spoke:"
        error spoke_api GET nodes
        return 1
    }
    debug_log "Spoke API is at $SPOKE_URL"
}

# Forwards SPOKE_PORT to the spoke for the whole suite. kubectl port-forward exits for good when
# its tunnel breaks (on GKE, when a node carrying the API server's tunnel goes away), so it is
# started again each time.
spoke_port_forward() {
    while true; do
        kubectl port-forward -n "$CEDANA_NAMESPACE" "svc/$SPOKE_SERVICE" "$SPOKE_PORT":8090 || true
        sleep 1
    done
}

# Saves the spoke's CA, which the spoke publishes once it is up
spoke_ca_saved() {
    kubectl get configmap cedana-spoke-ca -n "$CEDANA_NAMESPACE" -o jsonpath='{.data.ca\.crt}' >"$SPOKE_CA" && [ -s "$SPOKE_CA" ]
}

teardown_spoke_access() {
    if [ -n "${SPOKE_PORT_FORWARD_PID:-}" ]; then
        local forward
        forward=$(pgrep -P "$SPOKE_PORT_FORWARD_PID")
        kill "$SPOKE_PORT_FORWARD_PID" $forward 2>/dev/null || true
    fi
    kubectl delete clusterrolebinding "$SPOKE_ACCOUNT" --ignore-not-found --wait=false &>/dev/null || true
}

# Calls the spoke's API. Prints the response, and fails unless the call succeeded.
# @param $1: Method
# @param $2: Path under the cluster (e.g. "operations:checkpoint")
# @param $3: JSON payload (optional)
spoke_api() {
    local method="$1"
    local path="$2"
    local payload="${3:-}"

    # Curl's exit 7 is a connection refused: the port-forward is being started again, and the
    # request never reached the spoke, so even a POST is safe to send again.
    local response rc
    for _ in $(seq 1 15); do
        rc=0
        response=$(curl -s --max-time 30 --cacert "$SPOKE_CA" -X "$method" "$SPOKE_URL/$path" \
                -H "Authorization: Bearer $SPOKE_TOKEN" \
                -H "Content-Type: application/json" \
                ${payload:+-d "$payload"} \
            -w "%{http_code}") || rc=$?
        [ "$rc" -eq 7 ] || break
        sleep 2
    done

    local http_code="${response: -3}"
    local body="${response%???}"

    if [ "$http_code" = "200" ]; then
        echo "$body"
        return 0
    else
        error_log "$method $path failed (HTTP $http_code): $body"
        return 1
    fi
}

# The helper of every node that runs one is connected to the spoke, so the node can checkpoint
spoke_nodes_ready() {
    local wanted ready
    wanted=$(kubectl get daemonset cedana-helper -n "$CEDANA_NAMESPACE" -o jsonpath='{.status.desiredNumberScheduled}')
    ready=$(spoke_api GET nodes | jq '.ready // 0')
    [ "${wanted:-0}" -gt 0 ] && [ "${ready:-0}" -ge "$wanted" ]
}

# Starts a checkpoint of a pod
# @param $1: Pod name
# @param $2: Namespace (optional, defaults to $NAMESPACE)
# @param $3: Checkpoint directory, overriding the configured one (optional)
# Returns: Operation ID (the checkpoint operation's), for polling and to restore from
checkpoint_pod() {
    local name="$1"
    local namespace="${2:-$NAMESPACE}"
    local directory="${3:-}"

    if [ -z "$name" ]; then
        error_log "checkpoint_pod requires pod name"
        return 1
    fi

    debug_log "Checkpointing pod '$namespace/$name'..."

    # A pod of its own is a workload by its name
    local payload
    payload=$(jq -n --arg name "$name" --arg namespace "$namespace" --arg directory "$directory" \
        '{"name": $name, "namespace": $namespace, "storage": $directory}')

    spoke_api POST operations:checkpoint "$payload" | jq -er '.id'
}

# Restores a checkpoint into a new pod, named <pod>-restored-<suffix>
# @param $1: Operation ID from checkpoint operation
# Returns: Operation ID (the restore operation's), for polling
restore_pod() {
    local operation_id="$1"

    if [ -z "$operation_id" ]; then
        error_log "restore_pod requires operation_id"
        return 1
    fi

    local checkpoint_id
    checkpoint_id=$(spoke_api GET "operations/$operation_id" | jq -er '.checkpointId') || return 1

    debug_log "Restoring pod from checkpoint '$checkpoint_id'..."

    spoke_api POST operations:restore "$(jq -n --arg id "$checkpoint_id" '{"checkpoint_id": $id}')" | jq -er '.id'
}

# The state of a checkpoint or restore (OPERATION_STATE_RUNNING, _SUCCEEDED, _FAILED,
# _CANCELLED, _UNCONFIRMED or _TIMED_OUT), or nothing
# @param $1: Operation ID
get_operation_state() {
    spoke_api GET "operations/$1" 2>/dev/null | jq -r '.state // empty' 2>/dev/null
}

# A test-owned local dump can be unavailable even though the manifest remains
# readable. Keep the manifest intact so placement succeeds and the runtime tries it.
withhold_test_dump() {
    local dir="$1" manifest dump
    local manifests=("$dir"/*.manifest.json)
    if [ "${#manifests[@]}" != 1 ] || [ ! -f "${manifests[0]}" ]; then
        error_log "Expected one test manifest under $dir"
        return 1
    fi
    manifest=${manifests[0]}
    dump=${manifest%.manifest.json}
    mv -- "$dump" "$dump.withheld"
}

# Require the actual runtime fallback, not just a Running pod or any failed restore.
wait_for_fallback() {
    local id="$1" deadline=$((SECONDS + $2)) op state
    while [ "$SECONDS" -lt "$deadline" ]; do
        op=$(spoke_api GET "operations/$id") || return 1
        state=$(jq -r '.state' <<<"$op") || return 1
        case "$state" in
            OPERATION_STATE_RUNNING) sleep 2 ;;
            OPERATION_STATE_FAILED)
                if jq -e '.failureReason == "FAILURE_REASON_STARTED_FRESH" and (.message | length > 0) and any(.stages[]; .name == "restore" and (.error | length > 0))' <<<"$op" >/dev/null; then
                    return 0
                fi
                break
                ;;
            *) break ;;
        esac
    done
    error_log "Expected cold-start fallback for $id, got $(jq -c '{state, failureReason, message}' <<<"${op:-}")"
    return 1
}

# Polls a checkpoint or restore until it ends. Only confirmed success passes.
# @param $1: Operation ID
# @param $2: Operation type (checkpoint|restore) for logging
# @param $3: Timeout in seconds (optional, defaults to 300)
poll_operation() {
    local operation_id="$1"
    local operation="${2:-operation}"
    local timeout_seconds=${3:-300}
    local interval=2

    if [ -z "$operation_id" ]; then
        error_log "poll_operation requires operation_id"
        return 1
    fi

    debug_log "Polling $operation operation '$operation_id'..."

    local op="" state=""
    for _ in $(seq 1 $((timeout_seconds / interval))); do
        op=$(spoke_api GET "operations/$operation_id")
        state=$(echo "$op" | jq -r '.state // empty' 2>/dev/null)
        case "$state" in
            OPERATION_STATE_SUCCEEDED)
                debug_log "$operation operation completed successfully"
                return 0
                ;;
            "" | OPERATION_STATE_RUNNING) ;;
            *)
                error_log "$operation operation ended as $state: $(echo "$op" | jq -r '"\(.failureReason // "no reason"): \(.message // "no message")"')"
                return 1
                ;;
        esac
        sleep $interval
    done

    error_log "Timeout waiting for $operation operation '$operation_id' to complete (last state: ${state:-none})"
    return 1
}
