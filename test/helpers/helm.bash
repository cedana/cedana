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

# Installs the chart under test, with this build's images and plugins.
helm_install_cedana() {
    local cluster_name="$1"
    local namespace="$2"

    local chart="$HELM_CHART"

    debug_log "Installing helm chart... (chart: ${chart:-latest}, namespace: $namespace, cluster: $cluster_name)"
    local helm_cmd

    # Use upgrade --install for idempotent installs
    if [ -e "$chart" ]; then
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
    helm_cmd="$helm_cmd --set spoke.clusterName=$cluster_name"
    # Enrolled with Cedana Cloud, which stores cedana:// checkpoints and lets the nodes pull the images
    local enrollment
    enrollment=$(cloud_enrollment_token) || {
        error_log "Could not make an enrollment token"
        return 1
    }
    helm_cmd="$helm_cmd --set spoke.enrollment.token=$enrollment"
    helm_cmd="$helm_cmd --set spoke.enrollment.cloudUrl=$CEDANA_CLOUD_URL"
    # Images come from the Cloud the cluster enrolls with, which knows its token
    local registry="${CEDANA_CLOUD_URL#*://}"
    helm_cmd="$helm_cmd --set imageRegistry=${registry%%/*}"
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

    # This build's images and plugins, from environment variables
    # The provider's own values (e.g. where pods go on EKS), shell-quoted as helm_cmd runs through eval
    if [ -n "$HELM_PROVIDER_ARGS" ]; then
        helm_cmd="$helm_cmd $HELM_PROVIDER_ARGS"
    fi
    if [ -n "$SPOKE_REPO" ]; then
        helm_cmd="$helm_cmd --set spoke.image.repository=$SPOKE_REPO"
    fi
    if [ -n "$SPOKE_DIGEST" ]; then
        helm_cmd="$helm_cmd --set spoke.image.digest=$SPOKE_DIGEST"
    elif [ -n "$SPOKE_TAG" ]; then
        helm_cmd="$helm_cmd --set spoke.image.tag=$SPOKE_TAG"
    fi
    if [ -n "$UI_REPO" ]; then
        helm_cmd="$helm_cmd --set ui.image.repository=$UI_REPO"
    fi
    if [ -n "$UI_DIGEST" ]; then
        helm_cmd="$helm_cmd --set ui.image.digest=$UI_DIGEST"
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
    if [ -n "$CEDANA_PLUGINS_OCI_RUNTIME_VERSION" ]; then
        helm_cmd="$helm_cmd --set config.pluginsOciRuntimeVersion=$CEDANA_PLUGINS_OCI_RUNTIME_VERSION"
    fi
    if [ "$GPU" == "1" ] && [ -n "$CEDANA_PLUGINS_GPU_VERSION" ]; then
        helm_cmd="$helm_cmd --set config.pluginsGpuVersion=$CEDANA_PLUGINS_GPU_VERSION"
    fi
    if [ -n "$CEDANA_PLUGINS_STREAMER_VERSION" ]; then
        helm_cmd="$helm_cmd --set config.pluginsStreamerVersion=$CEDANA_PLUGINS_STREAMER_VERSION"
    fi

    helm_cmd="$helm_cmd --wait --timeout=7m"

    debug "$helm_cmd" || {
        error_log "Failed to install helm chart"
        error kubectl logs -n "$namespace" -l app.kubernetes.io/instance=cedana --tail=1000 --prefix=true
        return 1
    }
    debug_log "Helm chart installed"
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
        # An uninstall whose uninstaller never ran (its image could not be pulled) leaves the
        # namespace and the uninstaller behind on the shared clusters
        delete_namespace "$namespace"
        return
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
