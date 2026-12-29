#!/bin/bash

################################################################################
# Setup and Configuration
################################################################################

export CEDANA_CHECKPOINT_COMPRESSION=${CEDANA_CHECKPOINT_COMPRESSION:-lz4}

source "${BATS_TEST_DIRNAME}"/../helpers/utils.bash
source "${BATS_TEST_DIRNAME}"/../helpers/daemon.bash
source "${BATS_TEST_DIRNAME}"/../helpers/slurm.bash

_find_slurm_samples() {
    [ -z "${SLURM_SAMPLES_DIR:-}" ] || return 0
    if [ -d "../cedana-samples/slurm" ]; then
        export SLURM_SAMPLES_DIR="../cedana-samples/slurm"
    elif [ -d "/cedana-samples/slurm" ]; then
        export SLURM_SAMPLES_DIR="/cedana-samples/slurm"
    elif [ -d "/tmp/cedana-samples/slurm" ]; then
        export SLURM_SAMPLES_DIR="/tmp/cedana-samples/slurm"
    elif [ -d "${GITHUB_WORKSPACE:-}/cedana-samples/slurm" ]; then
        export SLURM_SAMPLES_DIR="${GITHUB_WORKSPACE}/cedana-samples/slurm"
    else
        export SLURM_SAMPLES_DIR="/data/cedana-samples/slurm"
    fi
}

setup_suite() {
    check_cmd docker

    # A cluster set up by an earlier workflow step (SLURM_CLUSTER_READY=1) is used as it is
    if [ "${SLURM_CLUSTER_READY:-0}" = "1" ]; then
        debug_log "Cluster already set up (SLURM_CLUSTER_READY=1), skipping setup"
        _find_slurm_samples
        return 0
    fi

    if [ -z "${CEDANA_SLURM_DIR:-}" ]; then
        if [ -d "../cedana-slurm" ]; then
            export CEDANA_SLURM_DIR="../cedana-slurm"
        elif [ -d "/cedana-slurm" ]; then
            export CEDANA_SLURM_DIR="/cedana-slurm"
        elif [ -d "${GITHUB_WORKSPACE:-}/cedana-slurm" ]; then
            export CEDANA_SLURM_DIR="${GITHUB_WORKSPACE}/cedana-slurm"
        else
            error_log "CEDANA_SLURM_DIR not set and cedana-slurm not found"
            return 1
        fi
    fi

    setup_slurm_cluster
    setup_slurm_accounting
    _find_slurm_samples
    install_cedana_in_slurm
    setup_slurm_samples || return 1
    [ -z "${SLURM_SUBMIT_USER:-}" ] || setup_slurm_unprivileged_user || return 1

    debug_log "SLURM test suite setup complete"
}

teardown_suite() {
    # Only tear down a cluster this suite created; one set up earlier may still be needed by a
    # later test run in the same job.
    if [ "${SLURM_CLUSTER_READY:-0}" != "1" ]; then
        uninstall_cedana_from_slurm || true # it says what it left; the cluster goes either way
        teardown_slurm_cluster
    fi
}
