#!/usr/bin/env bash

install_helm() {
    if command -v helm &>/dev/null; then
        debug_log "helm is already installed"
        return 0
    fi
    debug_log "Installing helm..."
    curl -fsSL -o /tmp/get_helm.sh https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3
    chmod 700 /tmp/get_helm.sh
    /tmp/get_helm.sh
    rm -f /tmp/get_helm.sh
    debug_log "helm installed"
}

# Installs (or upgrades to) the chart under test, with this build's images and plugins. With a
# released chart version ("latest" for the latest), installs that chart as it was released
# instead: only this deployment's values, with its own images and plugins (e.g. the previous
# release, to upgrade from).
helm_install_cedana() {
    local cluster_id="$1"
    local namespace="$2"
    local released="${3:-}"

    local chart="$HELM_CHART"
    if [ -n "$released" ]; then
        chart=""
        if [ "$released" != "latest" ]; then
            chart="$released"
        fi
    fi

    debug_log "Installing helm chart... (chart: ${chart:-latest}, namespace: $namespace, cluster_id: $cluster_id)"
    local helm_cmd

    # Use upgrade --install for idempotent installs
    if [ -z "$released" ] && [ -e "$chart" ]; then
        debug_log "Using local helm chart at $chart"
        helm_cmd="helm upgrade --install cedana $chart" # local path to chart
        if [ -f "$chart/.values.yaml" ]; then
            debug_log "Using additional values from $chart/.values.yaml"
            helm_cmd="$helm_cmd -f $chart/.values.yaml"
        fi
    elif [ -n "$chart" ]; then
        debug_log "Using helm chart version $chart from OCI registry"
        helm_cmd="helm upgrade --install cedana oci://registry-1.docker.io/cedana/cedana-helm --version $chart"
    else
        debug_log "Using latest helm chart from OCI registry"
        helm_cmd="helm upgrade --install cedana oci://registry-1.docker.io/cedana/cedana-helm" # latest
    fi

    # This deployment's values
    helm_cmd="$helm_cmd --create-namespace -n $namespace"
    helm_cmd="$helm_cmd --set config.url=$CEDANA_URL"
    helm_cmd="$helm_cmd --set config.authToken=$CEDANA_AUTH_TOKEN"
    helm_cmd="$helm_cmd --set config.clusterId=$cluster_id"
    if [ -n "${REGISTRY_TOKEN:-}" ]; then
        create_namespace "$namespace"
        kubectl create secret docker-registry cedana-ci-pull -n "$namespace" --docker-server=registry.cedana.ai \
            --docker-username="$(echo "$REGISTRY_URL" | cut -d/ -f3)" --docker-password="$REGISTRY_TOKEN" \
            --dry-run=client -o yaml | kubectl apply -f - >/dev/null
        helm_cmd="$helm_cmd --set imagePullSecrets[0].name=cedana-ci-pull"
    fi
    helm_cmd="$helm_cmd --set config.logLevel=$CEDANA_LOG_LEVEL"
    helm_cmd="$helm_cmd --set config.checkpointDir=$CEDANA_CHECKPOINT_DIR"
    helm_cmd="$helm_cmd --set config.checkpointStreams=$CEDANA_CHECKPOINT_STREAMS"
    helm_cmd="$helm_cmd --set config.checkpointCompression=$CEDANA_CHECKPOINT_COMPRESSION"
    helm_cmd="$helm_cmd --set config.awsAccessKeyId=$AWS_ACCESS_KEY_ID"
    helm_cmd="$helm_cmd --set config.awsSecretAccessKey=$AWS_SECRET_ACCESS_KEY"
    helm_cmd="$helm_cmd --set config.awsRegion=$AWS_REGION"
    helm_cmd="$helm_cmd --set hostConfig.containerdAddress=$CONTAINERD_ADDRESS"
    helm_cmd="$helm_cmd --set config.profiling=$CEDANA_PROFILING_ENABLED"
    helm_cmd="$helm_cmd --set config.metrics=$CEDANA_METRICS_ENABLED"
    if [ "$GPU" != "1" ]; then
        helm_cmd="$helm_cmd --set config.pluginsGpuVersion=none"
    fi
    helm_cmd="$helm_cmd --set config.gpuDedupEnabled=${CEDANA_GPU_DEDUP_ENABLED:-false}"
    if [ -n "$CEDANA_GPU_SHM_SIZE" ]; then
        helm_cmd="$helm_cmd --set config.gpuShmSize=$CEDANA_GPU_SHM_SIZE"
    fi

    # This build's images and plugins, from environment variables. Not for a released chart,
    # which installs its own.
    if [ -z "$released" ]; then
        helm_cmd="$helm_cmd --set spoke.clusterName=$cluster_id"
        if [ -n "$SPOKE_REPO" ]; then
            helm_cmd="$helm_cmd --set spoke.image.repository=$SPOKE_REPO"
        fi
        if [ -n "$SPOKE_DIGEST" ]; then
            helm_cmd="$helm_cmd --set spoke.image.digest=$SPOKE_DIGEST"
        elif [ -n "$SPOKE_TAG" ]; then
            helm_cmd="$helm_cmd --set spoke.image.tag=$SPOKE_TAG"
        fi
        if [ -n "$HELPER_REPO" ]; then
            helm_cmd="$helm_cmd --set daemonHelper.image.repository=$HELPER_REPO"
        fi
        if [ -n "$HELPER_DIGEST" ]; then
            helm_cmd="$helm_cmd --set daemonHelper.image.digest=$HELPER_DIGEST"
        elif [ -n "$HELPER_TAG" ]; then
            helm_cmd="$helm_cmd --set daemonHelper.image.tag=$HELPER_TAG"
        fi

        if [ -n "$CEDANA_PLUGINS_BUILDS" ]; then
            helm_cmd="$helm_cmd --set config.pluginsBuilds=$CEDANA_PLUGINS_BUILDS"
        fi
        if [ -n "$CEDANA_PLUGINS_NATIVE_VERSION" ]; then
            helm_cmd="$helm_cmd --set config.pluginsNativeVersion=$CEDANA_PLUGINS_NATIVE_VERSION"
        fi
        if [ -n "$CEDANA_PLUGINS_CRIU_VERSION" ]; then
            helm_cmd="$helm_cmd --set config.pluginsCriuVersion=$CEDANA_PLUGINS_CRIU_VERSION"
        fi
        if [ -n "$CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION" ]; then
            helm_cmd="$helm_cmd --set config.pluginsContainerdRuntimeVersion=$CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION"
        fi
        if [ "$GPU" == "1" ] && [ -n "$CEDANA_PLUGINS_GPU_VERSION" ]; then
            helm_cmd="$helm_cmd --set config.pluginsGpuVersion=$CEDANA_PLUGINS_GPU_VERSION"
        fi
        if [ -n "$CEDANA_PLUGINS_STREAMER_VERSION" ]; then
            helm_cmd="$helm_cmd --set config.pluginsStreamerVersion=$CEDANA_PLUGINS_STREAMER_VERSION"
        fi
    fi

    helm_cmd="$helm_cmd --wait --timeout=7m"

    debug "$helm_cmd" || {
        error_log "Failed to install helm chart"
        error kubectl logs -n "$namespace" -l app.kubernetes.io/instance=cedana --tail=1000 --prefix=true
        return 1
    }
    debug_log "Helm chart installed"
}

# Installs the plugins of the build under test, from the files in the working directory, as
# test_k8s.yml does on K3s (CEDANA_PLUGINS_BUILDS=local): e.g. again after a released chart's
# helper installed its own
install_local_plugins() {
    debug_log "Installing this build's plugins..."
    sudo -E cedana plugin install runc crun containerd containerd/runtime-runc criu \
        storage/cedana storage/s3 storage/gcs || return 1
    if [ "${GPU:-0}" = "1" ]; then
        sudo -E cedana plugin install gpu || return 1
    fi
    if [ "${STREAMER:-false}" = "true" ]; then
        sudo -E cedana plugin install streamer || return 1
    fi
}

# Upgrades the installed (released) chart to the one under test, the way customers do. The
# chart it upgrades from is exported as UPGRADE_FROM.
helm_upgrade_cedana() {
    local cluster_id="$1"
    local namespace="$2"

    UPGRADE_FROM=$(helm list -n "$namespace" -o json | jq -r '.[] | select(.name == "cedana") | .chart')
    export UPGRADE_FROM

    debug_log "Upgrading from $UPGRADE_FROM to this chart..."
    # The released chart's helper installed its own plugins over this build's
    if [ "${CEDANA_PLUGINS_BUILDS:-}" = "local" ]; then
        install_local_plugins || return 1
    fi
    helm_install_cedana "$cluster_id" "$namespace" &&
        kubectl rollout status daemonset/cedana-helper -n "$namespace" --timeout=5m
}

helm_is_cedana_installed() {
    local namespace="$1"

    helm status cedana -n "$namespace" &>/dev/null
    return $?
}

helm_uninstall_cedana() {
    local namespace="$1"

    debug_log "Uninstalling helm chart..."

    if ! helm_is_cedana_installed "$namespace"; then
        debug_log "Helm chart is not installed"
        return 0
    fi

    helm uninstall cedana -n "$namespace" --wait --timeout=2m --ignore-not-found || {
        error_log "Failed to uninstall helm chart"
        return 1
    }

    debug_log "Waiting for all pods in $namespace namespace to terminate..."

    wait_for_cmd_fail 120 "kubectl get pods -n $namespace --no-headers 2>/dev/null | grep -q ."
    wait_for_cmd_fail 30 "kubectl get namespaces | grep -q $namespace"

    debug_log "Helm chart uninstalled successfully"
}
