#!/usr/bin/env bats

# bats file_tags=k8s,kubernetes,ui

# The UI the chart runs beside the spoke: it needs nothing outside the cluster, and a Kubernetes
# token signs in to it.

load ../helpers/utils
load ../helpers/k8s
load ../helpers/helm
load ../helpers/spoke

UI_PORT=18300

setup_file() {
    kubectl rollout status deployment/cedana-ui -n "$CEDANA_NAMESPACE" --timeout=300s
    kubectl port-forward -n "$CEDANA_NAMESPACE" svc/cedana-ui "$UI_PORT":80 &>/tmp/ui-port-forward.log &
    echo $! >/tmp/ui-port-forward.pid
    wait_for_cmd 60 curl -sf "http://localhost:$UI_PORT/healthz"
}

teardown_file() {
    kill "$(cat /tmp/ui-port-forward.pid)" 2>/dev/null || true
}

# bats test_tags=ui
@test "The UI in the cluster serves the app, signed in with a Kubernetes token" {
    local url="http://localhost:$UI_PORT"
    local out node

    out=$(curl -sf "$url/")
    [[ "$out" == *'<div id="root">'* ]]

    out=$(curl -sf "$url/config.js")
    [[ "$out" == *'"AUTH_MODE": "kubernetes"'* ]]

    # The API, through the UI's own origin, as the browser calls it
    out=$(curl -s -o /dev/null -w "%{http_code}" "$url/v1/clusters/local/nodes")
    [ "$out" = "401" ]

    # The spoke lists only the nodes Cedana's helper runs on
    node=$(kubectl get pods -n "$CEDANA_NAMESPACE" -l app.kubernetes.io/component=helper -o jsonpath='{.items[0].spec.nodeName}')
    [ -n "$node" ]
    out=$(curl -sf "$url/v1/clusters/local/nodes" -H "Authorization: Bearer $SPOKE_TOKEN")
    [[ "$out" == *"$node"* ]]

    # Each is healthy: a check that fails on a node that works would show here
    for _ in $(seq 30); do
        out=$(curl -sf "$url/v1/clusters/local/nodes" -H "Authorization: Bearer $SPOKE_TOKEN" |
            jq -r '.nodes[] | select(.state != "NODE_STATE_READY") | "\(.name) \(.state): \(.stateReason)"')
        [ -n "$out" ] || break
        sleep 2
    done
    echo "$out"
    [ -z "$out" ]
}
