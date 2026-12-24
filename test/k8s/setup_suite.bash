#!/bin/bash

# This file contains setup functions that run for the duration of the test suite run.

################################################################################
# Unified Kubernetes Tests
################################################################################
#
# This test file runs against any Kubernetes cluster using the provider abstraction.
# Select provider via PROVIDER environment variable.
#
# Providers:
#   generic  - Pre-configured cluster (default) - requires kubectl to be configured
#   aws/eks  - Amazon EKS - requires AWS credentials
#   gcp/gke  - Google GKE - requires GCP credentials
#   nebius   - Nebius Cloud - requires Nebius credentials, creates GPU nodegroups
#   k3s      - Local K3s - creates fresh cluster
#
# Environment variables:
#   PROVIDER                        - Provider to use (default: generic)
#   KUBECONFIG                      - Path to kubeconfig for generic provider (default: ~/.kube/config)
#   CLUSTER_NAME                    - Name the spoke gives this cluster (default: auto-generated)
#   CEDANA_CLOUD_*                  - Cedana Cloud and the machine user the cluster is enrolled as
#                                     (see helpers/cloud.bash)
#   SKIP_HELM                       - If set to "1", skip helm install/uninstall (assumes Cedana is already installed)
#   GPU                             - If set to "1", run GPU tests
#   CEDANA_NAMESPACE                - Namespace for Cedana components (default: cedana-system)
#   NAMESPACE                       - Namespace for test pods (default: test)
#   SAMPLES_DIR                     - Path to cedana-samples/kubernetes (default: auto-detect)
#   SAMPLES_IMAGE                   - cedana-samples' lite image the pods run (default: the run's, in
#                                     /cedana-samples/.image, else cedana/cedana-samples:cuda-lite)
#   SPOKE_REPO                      - Image of the spoke (with SPOKE_DIGEST or SPOKE_TAG), the chart's if not set;
#                                     HELPER_REPO, HELPER_DIGEST and HELPER_TAG likewise for the helper

################################################################################
# Setup and Configuration
################################################################################

# Defaults for remote checkpoint storage
export CEDANA_CHECKPOINT_DIR=${CEDANA_CHECKPOINT_DIR:-cedana://ci}
export CEDANA_CHECKPOINT_COMPRESSION=${CEDANA_CHECKPOINT_COMPRESSION:-lz4}

source "${BATS_TEST_DIRNAME}"/../helpers/utils.bash
source "${BATS_TEST_DIRNAME}"/../helpers/containerd.bash
source "${BATS_TEST_DIRNAME}"/../helpers/daemon.bash
source "${BATS_TEST_DIRNAME}"/../helpers/providers/provider.bash
source "${BATS_TEST_DIRNAME}"/../helpers/k8s.bash
source "${BATS_TEST_DIRNAME}"/../helpers/helm.bash
source "${BATS_TEST_DIRNAME}"/../helpers/spoke.bash
source "${BATS_TEST_DIRNAME}"/../helpers/cloud.bash

# daemon.bash turns on GPU restore verification for the tests' own daemons. Here only cedana-oci-runtime
# (restores) would get it, through containerd's environment on K3s, and not the node's daemon
# (dumps), so no checkpoint would have what it verifies against.
unset CEDANA_GPU_VERIFY

# Generate cluster name if not provided
if [ -z "$CLUSTER_NAME" ]; then
    CLUSTER_NAME="test-${PROVIDER}-$(unix_nano)"
fi
export CLUSTER_NAME
export NAMESPACE="${NAMESPACE:-test}"
export CEDANA_NAMESPACE="${CEDANA_NAMESPACE:-cedana-system}"
export TAIL_PID=""

setup_suite() {
    if [ "${SKIP_HELM:-0}" != "1" ]; then
        check_env CEDANA_CLOUD_URL
        check_env CEDANA_CLOUD_TOKEN_URL
        check_env CEDANA_CLOUD_CLIENT_ID
        check_env CEDANA_CLOUD_CLIENT_SECRET
    fi

    install_kubectl
    install_helm
    install_k9s

    setup_samples
    setup_cluster

    # Verify kubectl connectivity
    if ! kubectl cluster-info &>/dev/null; then
        error_log "Cannot connect to Kubernetes cluster after provider setup."
        return 1
    fi

    debug_log "Connected to $PROVIDER cluster: $(kubectl config current-context)"

    # Start tailing logs in background
    tail_all_logs "$CEDANA_NAMESPACE" 600 &
    TAIL_PID=$!

    # Install Cedana helm chart unless skipped
    if [ "${SKIP_HELM:-0}" != "1" ]; then
        # What a cancelled run left: its release, and the cluster's enrollment (its id is the UID of
        # kube-system, the same each run), which would refuse this run's new enrollment token.
        # One stopped halfway may not uninstall as it should, which is for teardown to test, not this
        helm_uninstall_cedana "$CEDANA_NAMESPACE" || {
            helm uninstall cedana -n "$CEDANA_NAMESPACE" --no-hooks --wait --timeout=2m --ignore-not-found
            delete_namespace "$CEDANA_NAMESPACE"
        }
        cloud_unenroll "$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"
        cloud_forget_stale
        helm_install_cedana "$CLUSTER_NAME" "$CEDANA_NAMESPACE"
    else
        debug_log "Skipping helm install (SKIP_HELM=1)"
    fi

    wait_for_ready "$CEDANA_NAMESPACE" 600

    # Restart log tailing (as it can be broken on kubelet restart)
    if [ -n "$TAIL_PID" ]; then
        pkill -P "$TAIL_PID" 2>/dev/null || true
        tail_all_logs "$CEDANA_NAMESPACE" 120 &
        TAIL_PID=$!
    fi

    # Create test namespace
    delete_namespace "$NAMESPACE"
    create_namespace "$NAMESPACE"

    setup_spoke_access
}

teardown_suite() {
    # Collect what's needed to debug a failure (uploaded by CI), before anything is torn down
    collect_diagnostics "${K8S_DIAGNOSTICS_DIR:-/tmp/k8s-diagnostics}" || true

    # Stop log tailing
    if [ -n "$TAIL_PID" ]; then
        pkill -P "$TAIL_PID" 2>/dev/null || true
    fi

    teardown_spoke_access

    # Clean up test namespace. Force delete any pod still Terminating first and
    # bound the namespace delete, so a stuck pod cannot hang the suite forever.
    delete_pods_or_force "$NAMESPACE" 120
    delete_namespace "$NAMESPACE" --force --timeout=120s

    # Clean up any leftover PVs from tests
    kubectl delete pv --all --wait=false 2>/dev/null || true

    # Uninstall helm chart unless skipped
    if [ "${SKIP_HELM:-0}" != "1" ]; then
        # The chart's pre-delete hook deregisters the cluster; this removes it if the hook could not
        helm_uninstall_cedana "$CEDANA_NAMESPACE"
        cloud_unenroll "$(kubectl get namespace kube-system -o jsonpath='{.metadata.uid}')"
    else
        debug_log "Skipping helm uninstall"
    fi

    # Teardown cluster using provider
    teardown_cluster
}
