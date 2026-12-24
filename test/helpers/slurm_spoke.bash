#!/usr/bin/env bash

######################################
### Cedana Spoke Helpers for SLURM ###
######################################
#
# A SLURM cluster's Cedana API is its spoke, which runs on the first login node, as an install's does.
# Every node's helper (cedana-slurm helper) connects to it, and callers prove who they are with
# MUNGE: a fresh `munge -s cedana-spoke` credential per request, as the bearer token. Calls here are
# made from inside the spoke's node, as root, who administers the cluster.

SLURM_SPOKE_API_PORT=8090
SLURM_SPOKE_GRPC_PORT=8091
SLURM_SPOKE_CA=/etc/cedana/spoke-ca.crt
# The UI the spoke serves, on its node's loopback, as install-release.sh sets it up
SLURM_SPOKE_UI_PORT=3000
SLURM_SPOKE_UI_DIR=/usr/local/share/cedana-ui
# Where the spoke has the nodes keep checkpoints. Each node writes to its own disk, so a checkpoint
# restores on the node that took it; the tests run one compute node.
SLURM_SPOKE_STORAGE="${SLURM_SPOKE_STORAGE:-/var/lib/cedana/checkpoints}"

# The node the spoke runs on: the first login node, or compute node on a cluster without one.
slurm_spoke_container() {
    { [ "$LOGIN_NODES" -ge 1 ] && _slurm_login_containers || _slurm_compute_containers; } | awk '{print $1}'
}

# config slurm.spoke of every node: the spoke's node, by its hostname, and its gRPC port.
slurm_spoke_address() {
    echo "$(slurm_spoke_container):$SLURM_SPOKE_GRPC_PORT"
}

# Installs the spoke on its node and starts it as a service, unenrolled: it serves this cluster alone. The binary
# comes from CEDANA_SPOKE_BIN, or else is taken out of the propagator image CEDANA_SPOKE_IMAGE.
# With CEDANA_UI_IMAGE, it also serves the UI's files, taken out of that cedana-ui image.
start_slurm_spoke() {
    local spoke container
    container="$(slurm_spoke_container)"
    spoke="${CEDANA_SPOKE_BIN:-}"
    if [ -z "$spoke" ] && [ -n "${CEDANA_SPOKE_IMAGE:-}" ]; then
        local id
        spoke="$(mktemp -d)/cedana-spoke"
        id="$(docker create "$CEDANA_SPOKE_IMAGE")" &&
            docker cp "$id:/usr/local/bin/spoke" "$spoke" &&
            docker rm "$id" >/dev/null || {
            error_log "Could not take the spoke out of $CEDANA_SPOKE_IMAGE"
            return 1
        }
    fi
    if [ -z "$spoke" ] || [ ! -f "$spoke" ]; then
        error_log "No spoke binary: set CEDANA_SPOKE_BIN, or CEDANA_SPOKE_IMAGE to a cedana-propagator image"
        return 1
    fi

    if [ -n "${CEDANA_UI_IMAGE:-}" ]; then
        local id ui
        ui="$(mktemp -d)"
        id="$(docker create "$CEDANA_UI_IMAGE")" &&
            docker cp "$id:/srv/." "$ui" &&
            docker rm "$id" >/dev/null &&
            rm -f "$ui/config.js" &&
            docker exec "$container" mkdir -p "$SLURM_SPOKE_UI_DIR" &&
            docker cp "$ui/." "$container:$SLURM_SPOKE_UI_DIR" || {
            error_log "Could not take the UI out of $CEDANA_UI_IMAGE"
            return 1
        }
    fi

    docker cp "$spoke" "$container:/usr/local/sbin/cedana-spoke" &&
        docker exec "$container" chmod 0755 /usr/local/sbin/cedana-spoke || {
        error_log "Could not install the spoke on $container"
        return 1
    }
    run_slurm_spoke
}

# Runs the spoke installed on its node, in place of the one running there: with the storage
# SLURM_SPOKE_STORAGE and, given an enrollment token, enrolled with Cedana Cloud (cloud.bash).
#   run_slurm_spoke [enrollment token] [cluster name]
# shellcheck disable=SC2120 # the cedana:// tests pass them
run_slurm_spoke() {
    local container
    container="$(slurm_spoke_container)"
    info_log "Starting the spoke on $container..."
    docker exec -e STORAGE="$SLURM_SPOKE_STORAGE" -e HOST="$container" -e PORT="$SLURM_SPOKE_GRPC_PORT" \
        -e UI_DIR="$SLURM_SPOKE_UI_DIR" -e UI_LISTEN="127.0.0.1:$SLURM_SPOKE_UI_PORT" -e TOKEN="${1:-}" -e NAME="${2:-}" -e CLOUD="${CEDANA_CLOUD_URL:-}" \
        "$container" bash -c '
        set -euo pipefail
        mkdir -p /etc/cedana
        UI="" ENROLL=""
        [ -d "$UI_DIR" ] && UI="--ui-dir=$UI_DIR --ui-listen=$UI_LISTEN"
        if [ -n "$TOKEN" ]; then
            (umask 077 && printf "%s" "$TOKEN" >/etc/cedana/enrollment-token)
            ENROLL="--cloud=$CLOUD --enrollment-token-file=/etc/cedana/enrollment-token --cluster-name=$NAME"
        else
            rm -f /etc/cedana/enrollment-token /var/lib/cedana-spoke/credential.json
        fi
        cat >/etc/systemd/system/cedana-spoke.service <<EOF
[Unit]
Description=Cedana spoke
After=network-online.target munge.service

[Service]
ExecStart=/usr/local/sbin/cedana-spoke --platform=slurm --grpc-listen=:${PORT} --host-names=${HOST} --checkpoint-dir=${STORAGE} ${ENROLL} ${UI}
User=root
Restart=always
RestartSec=5
StandardOutput=append:/var/log/cedana-spoke.log
StandardError=append:/var/log/cedana-spoke.log

[Install]
WantedBy=multi-user.target
EOF
        systemctl daemon-reload
        systemctl enable cedana-spoke.service >/dev/null 2>&1
        systemctl restart cedana-spoke.service
    ' || {
        error_log "Could not start the spoke on $container"
        return 1
    }

    local waited=0
    while [ "$waited" -lt 60 ]; do
        docker exec "$container" curl -fsk "https://localhost:$SLURM_SPOKE_API_PORT/slurm/ca" >/dev/null 2>&1 && break
        sleep 2
        waited=$((waited + 2))
    done
    if [ "$waited" -ge 60 ]; then
        error_log "The spoke on $container did not answer within 60s"
        docker exec "$container" tail -40 /var/log/cedana-spoke.log 2>/dev/null || true
        return 1
    fi
    debug_log "The spoke answers on $container (${waited}s)"
}

# Waits until the helper of every compute node is connected to the spoke.
wait_for_slurm_helpers() {
    local timeout="${1:-120}" c node waited=0 missing
    while [ "$waited" -lt "$timeout" ]; do
        missing=""
        for c in $(_slurm_compute_containers); do
            node="$(docker exec "$c" hostname -s)"
            slurm_spoke_api GET /nodes 2>/dev/null |
                jq -e --arg n "$node" '[.nodes[]? | select(.name == $n and .ready)] | length > 0' >/dev/null 2>&1 ||
                missing+=" $node"
        done
        [ -z "$missing" ] && return 0
        sleep 3
        waited=$((waited + 3))
    done
    error_log "The helpers of$missing did not connect to the spoke within ${timeout}s"
    slurm_spoke_api GET /nodes || true
    for c in $(_slurm_compute_containers); do
        docker exec "$c" tail -30 /var/log/cedana-slurm.log 2>/dev/null || true
    done
    docker exec "$(slurm_spoke_container)" tail -40 /var/log/cedana-spoke.log 2>/dev/null || true
    return 1
}

# Has the cluster keep its checkpoints in another place: Cedana Cloud's storage, or SLURM_SPOKE_STORAGE as
# it was. An installed cluster is told by the installer, which its own operator would run again.
#   move_slurm_storage <directory or cedana:// path>
move_slurm_storage() {
    export SLURM_SPOKE_STORAGE="$1"
    if [ "$SLURM_INSTALL" != builds ]; then
        run_slurm_installer "CEDANA_CHECKPOINT_DIR=$1" || return 1
    elif [[ "$1" == cedana://* ]]; then
        run_slurm_spoke "$CEDANA_CLOUD_ENROLLMENT_TOKEN" "test-slurm-$(unix_nano)" || return 1
    else
        cloud_deregister "$(docker exec "$(slurm_spoke_container)" cat /var/lib/cedana-spoke/cluster-id)"
        run_slurm_spoke || return 1
    fi
    wait_for_slurm_helpers
}

# Calls the spoke's API of this cluster as root, and prints the answer. Fails, printing the answer
# to stderr, unless the spoke answered 2xx.
#   slurm_spoke_api <method> <path under /v1/clusters/local> [json body]
slurm_spoke_api() {
    local method="$1" path="$2" body="${3:-}" out code
    out="$(docker exec -e METHOD="$method" -e URL="https://localhost:$SLURM_SPOKE_API_PORT/v1/clusters/local$path" \
        -e BODY="$body" -e CA="$SLURM_SPOKE_CA" "$(slurm_spoke_container)" bash -c '
        args=(-sS -X "$METHOD" --cacert "$CA" -H "Authorization: Bearer $(munge -s cedana-spoke)" -w "\n%{http_code}")
        [ -n "$BODY" ] && args+=(-H "Content-Type: application/json" -d "$BODY")
        curl "${args[@]}" "$URL"
    ' 2>&1)" || {
        echo "$out" >&2
        return 1
    }
    code="${out##*$'\n'}"
    out="${out%$'\n'*}"
    if [[ "$code" != 2?? ]]; then
        echo "HTTP $code: $out" >&2
        return 1
    fi
    echo "$out"
}

# Asks the spoke to checkpoint a job, and prints the operation's id. A job is checkpointable once
# its monitor has registered with its node's helper, a moment after it starts: until then the spoke
# refuses, so this retries for a while.
checkpoint_slurm_job() {
    local job="$1" deadline=$((SECONDS + ${2:-60})) out
    while :; do
        if out="$(slurm_spoke_api POST /operations:checkpoint "{\"workload_id\": \"$job\"}" 2>&1)"; then
            jq -r '.id' <<<"$out"
            return 0
        fi
        if [ "$SECONDS" -ge "$deadline" ]; then
            error_log "The spoke did not checkpoint job $job: $out"
            return 1
        fi
        debug_log "Checkpoint of job $job refused, retrying: $out"
        sleep 3
    done
}

# Prints an operation, as the spoke has it.
slurm_operation() {
    slurm_spoke_api GET "/operations/$1"
}

# Waits for an operation to succeed; fails as soon as it ends otherwise.
wait_for_slurm_operation() {
    local id="$1" timeout="${2:-300}" op state
    local deadline=$((SECONDS + timeout))
    while [ "$SECONDS" -lt "$deadline" ]; do
        if op="$(slurm_operation "$id" 2>&1)"; then
            state="$(jq -r '.state // empty' <<<"$op")"
            case "$state" in
            OPERATION_STATE_SUCCEEDED)
                debug_log "Operation $id succeeded"
                return 0
                ;;
            OPERATION_STATE_FAILED | OPERATION_STATE_CANCELLED | OPERATION_STATE_TIMED_OUT | OPERATION_STATE_UNCONFIRMED)
                error_log "Operation $id ended $state: $(jq -c '{failureReason, message, stages}' <<<"$op")"
                return 1
                ;;
            esac
        fi
        sleep 3
    done
    error_log "Operation $id did not end within ${timeout}s (state ${state:-unknown})"
    [ -n "${op:-}" ] && echo "$op" >&2
    return 1
}

# Waits for a restore to end in the wrapper's cold start: failed, as started fresh, with the
# restore's error (as wait_for_fallback on Kubernetes).
wait_for_slurm_fallback() {
    local id="$1" deadline=$((SECONDS + ${2:-120})) op="" state
    while [ "$SECONDS" -lt "$deadline" ]; do
        op="$(slurm_operation "$id")" || return 1
        state="$(jq -r '.state' <<<"$op")"
        case "$state" in
        OPERATION_STATE_RUNNING) sleep 3 ;;
        OPERATION_STATE_FAILED)
            jq -e '.failureReason == "FAILURE_REASON_STARTED_FRESH" and (.message | length > 0) and any(.stages[]; .error | length > 0)' <<<"$op" >/dev/null && return 0
            break
            ;;
        *) break ;;
        esac
    done
    error_log "Expected the cold-start fallback for $id, got $(jq -c '{state, failureReason, message}' <<<"${op:-null}")"
    return 1
}

# Calls a node's door on a file of Cedana Cloud's storage, as root, and prints the answer.
#   slurm_cloud_file <upload|download|delete> <path>
slurm_cloud_file() {
    # shellcheck disable=SC2016 # expanded by the node's shell
    docker exec -e ACTION="$1" -e FILE="${2#cedana://}" "$(slurm_spoke_container)" bash -c '
        curl -sSf --unix-socket /run/cedana/door.sock -X POST "http://door/v1/storage/files:$ACTION" \
            -H "Content-Type: application/json" -d "{\"path\": \"$FILE\"}"'
}

# Prints where a checkpoint's dump is.
slurm_checkpoint_path() {
    slurm_spoke_api GET "/checkpoints/$1" | jq -er '.tasks[0].path'
}

# Breaks a checkpoint's dump in the nodes' storage, keeping its manifest, so the spoke still places
# its restore and the engine's restore of it fails.
break_slurm_checkpoint() {
    local id="$1" c broken=0
    if [[ "$SLURM_SPOKE_STORAGE" == cedana://* ]]; then
        slurm_cloud_file delete "$(slurm_checkpoint_path "$id")" >/dev/null
        return
    fi
    for c in $(_slurm_compute_containers); do
        # shellcheck disable=SC2016 # expanded by the node's shell
        docker exec -e STORAGE="$SLURM_SPOKE_STORAGE" -e ID="$id" "$c" bash -c '
            n=0
            for m in "$STORAGE"/*"$ID"*.manifest.json; do
                [ -e "$m" ] || continue
                d="${m%.manifest.json}"
                if [ -d "$d" ]; then rm -f "$d"/inventory.img; else rm -f "$d" && echo broken >"$d"; fi # not over it: the kernel may refuse that in a sticky directory
                n=$((n + 1))
            done
            [ "$n" -gt 0 ]' && broken=1
    done
    [ "$broken" = 1 ] || {
        error_log "No dump of checkpoint $id in $SLURM_SPOKE_STORAGE on the compute nodes"
        return 1
    }
}

# Asks the spoke to restore a checkpoint, which it submits as a new job of the checkpointed job's
# user; prints the restore operation.
restore_slurm_checkpoint() {
    slurm_spoke_api POST /operations:restore "{\"checkpoint_id\": \"$1\"}"
}

# Prints the operations of a job, newest first, one JSON object a line.
slurm_job_operations() {
    slurm_spoke_api GET "/operations?workload_id=$1" | jq -c '.operations[]?'
}
