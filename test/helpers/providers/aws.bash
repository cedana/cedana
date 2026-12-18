#!/usr/bin/env bash

########################
### AWS/EKS Provider ###
########################
#
# Environment variables:
#   AWS_ACCESS_KEY_ID     - AWS access key
#   AWS_SECRET_ACCESS_KEY - AWS secret key
#   AWS_REGION            - AWS region
#   EKS_CLUSTER_NAME      - EKS cluster name (default: cedana-ci-arm64)
#

export KUBECONFIG="${KUBECONFIG:-$HOME/.kube/config}"
export EKS_CLUSTER_NAME="${EKS_CLUSTER_NAME:-cedana-ci-arm64}"

_install_aws_cli() {
    debug_log "Installing AWS CLI..."

    if command -v aws &>/dev/null; then
        debug_log "AWS CLI already installed"
        return 0
    fi

    local arch
    arch=$(uname -m)

    debug curl -s "https://awscli.amazonaws.com/awscli-exe-linux-${arch}.zip" -o "/tmp/awscli.zip"
    debug unzip -qq /tmp/awscli.zip -d /tmp
    /tmp/aws/install --update
    rm -rf /tmp/awscli.zip /tmp/aws
    debug_log "AWS CLI installed"
}

_configure_aws_credentials() {
    debug_log "Configuring AWS credentials..."

    if [ -z "$AWS_ACCESS_KEY_ID" ] || [ -z "$AWS_SECRET_ACCESS_KEY" ] || [ -z "$AWS_REGION" ]; then
        error_log "AWS_ACCESS_KEY_ID, AWS_SECRET_ACCESS_KEY or AWS_REGION are not set"
        return 1
    fi

    aws configure set aws_access_key_id "$AWS_ACCESS_KEY_ID"
    aws configure set aws_secret_access_key "$AWS_SECRET_ACCESS_KEY"
    aws configure set default.region "$AWS_REGION"

    debug_log "AWS credentials configured"
}

setup_cluster() {
    _install_aws_cli
    _configure_aws_credentials

    debug_log "Setting up $EKS_CLUSTER_NAME EKS cluster..."

    aws eks update-kubeconfig --region "$AWS_REGION" --name "$EKS_CLUSTER_NAME" --kubeconfig "$KUBECONFIG"

    _ensure_default_storage_class || return 1

    debug_log "EKS cluster $EKS_CLUSTER_NAME is ready"
}

# The spoke keeps its state on a volume, and EKS (1.30 on) makes no default StorageClass. As an
# EKS customer would, the cluster gets a gp3 one from the EBS CSI driver it runs. EKS Auto Mode's
# driver makes volumes only for Auto Mode nodes, so then the spoke runs on one.
_ensure_default_storage_class() {
    kubectl get storageclass,csidriver -o wide 2>&1 | while IFS= read -r line; do debug_log "$line"; done

    local provisioner
    provisioner=$(kubectl get storageclass -o json | jq -r '[.items[] | select(.metadata.annotations["storageclass.kubernetes.io/is-default-class"] == "true")][0].provisioner // empty')
    if [ -z "$provisioner" ]; then
        for provisioner in ebs.csi.aws.com ebs.csi.eks.amazonaws.com; do
            kubectl get csidriver "$provisioner" &>/dev/null && break
            provisioner=""
        done
        if [ -z "$provisioner" ]; then
            error_log "EKS cluster $EKS_CLUSTER_NAME has no default StorageClass and no EBS CSI driver to make one with"
            return 1
        fi
        debug_log "Making gp3 the default StorageClass, provisioned by $provisioner"
        kubectl apply -f - <<EOF
apiVersion: storage.k8s.io/v1
kind: StorageClass
metadata:
  name: gp3
  annotations:
    storageclass.kubernetes.io/is-default-class: "true"
provisioner: $provisioner
parameters:
  type: gp3
volumeBindingMode: WaitForFirstConsumer
allowVolumeExpansion: true
EOF
    fi

    # The helper cannot set up Auto Mode's Bottlerocket nodes, so it stays on the others
    if [ "$provisioner" = ebs.csi.eks.amazonaws.com ]; then
        export HELM_PROVIDER_ARGS="--set-json 'spoke.nodeSelector={\"eks.amazonaws.com/compute-type\":\"auto\"}' --set-json 'daemonHelper.affinity={\"nodeAffinity\":{\"requiredDuringSchedulingIgnoredDuringExecution\":{\"nodeSelectorTerms\":[{\"matchExpressions\":[{\"key\":\"eks.amazonaws.com/compute-type\",\"operator\":\"NotIn\",\"values\":[\"auto\"]}]}]}}}'"
    fi
}

teardown_cluster() {
    debug_log "Tearing down EKS cluster $EKS_CLUSTER_NAME..."

    # NOTE: Since we reuse the cluster, we don't do anything here.
    # Add nodegroup deletion here if needed for GPU clusters.

    debug_log "EKS cluster $EKS_CLUSTER_NAME teardown complete"
}

# Optional: Create GPU nodegroup (can be called from tests if needed)
create_nodegroup() {
    local nodegroup_name="${1:-cedana-gpu-nodegroup}"
    debug_log "Creating EKS nodegroup $nodegroup_name..."
    # Implementation for creating GPU nodegroups on EKS
    # aws eks create-nodegroup ...
    debug_log "EKS nodegroup creation not implemented (using existing cluster)"
}

delete_nodegroup() {
    local nodegroup_name="${1:-cedana-gpu-nodegroup}"
    debug_log "Deleting EKS nodegroup $nodegroup_name..."
    # Implementation for deleting GPU nodegroups on EKS
    # aws eks delete-nodegroup ...
    debug_log "EKS nodegroup deletion not implemented (using existing cluster)"
}
