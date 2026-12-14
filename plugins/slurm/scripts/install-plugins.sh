#!/bin/bash
set -euo pipefail

CEDANA_PLUGINS_BUILDS=${CEDANA_PLUGINS_BUILDS:-"release"}
CEDANA_PLUGINS_NATIVE_VERSION=${CEDANA_PLUGINS_NATIVE_VERSION:-"latest"}
CEDANA_PLUGINS_CRIU_VERSION=${CEDANA_PLUGINS_CRIU_VERSION:-"latest"}
CEDANA_PLUGINS_SLURM_WLM_VERSION=${CEDANA_PLUGINS_SLURM_WLM_VERSION:-"latest"}
CEDANA_PLUGINS_GPU_VERSION=${CEDANA_PLUGINS_GPU_VERSION:-"latest"}
CEDANA_PLUGINS_STREAMER_VERSION=${CEDANA_PLUGINS_STREAMER_VERSION:-"latest"}
CEDANA_PLUGINS_CSX_VERSION=${CEDANA_PLUGINS_CSX_VERSION:-"latest"}
CEDANA_CHECKPOINT_DIR=${CEDANA_CHECKPOINT_DIR:-"/tmp"}
CEDANA_CHECKPOINT_STREAMS=${CEDANA_CHECKPOINT_STREAMS:-0}

# Detect the SLURM version string installed on this machine (e.g. "25.11.5").
_detect_slurm_version() {
    local ver=""
    for cmd in sinfo slurmd slurmctld; do
        if command -v "$cmd" &>/dev/null; then
            ver=$(LC_ALL=C "$cmd" --version 2>/dev/null | grep -oP '\d+\.\d+\.\d+' | head -1)
            [[ -n "$ver" ]] && break
        fi
    done
    echo "$ver"
}

# Convert a detected version string (e.g. "25.11.5") to a SLURM tag
# (e.g. "slurm-25-11-5-1") with the default RPM build-release suffix (-1).
_version_to_tag() {
    local ver="$1"
    echo "slurm-$(echo "$ver" | tr '.' '-')-1"
}

# Fetch the latest SLURM WLM version if "latest" is specified
if [[ "$CEDANA_PLUGINS_BUILDS" != "local" && "$CEDANA_PLUGINS_SLURM_WLM_VERSION" == "latest" ]]; then
    # Get the latest version from cedana plugin list slurm/wlm
    # Example output: "v0.9.291-slurm-25-11-5-1"
    # We extract just the version part: "v0.9.291" (or a release candidate, "v0.9.291-rc1")
    latest_version=$($APP_PATH plugin list slurm/wlm | awk '/AVAILABLE VERSION/ {getline; print $NF}')
    [[ -n "$latest_version" ]] || {
        echo "Error: could not parse version from 'cedana plugin list slurm/wlm'" >&2
        exit 1
    }
    CEDANA_PLUGINS_SLURM_WLM_VERSION=$(echo "$latest_version" | grep -oP '^v[0-9]+\.[0-9]+\.[0-9]+(-rc[0-9]+)?')
    detected_slurm_version=$(_detect_slurm_version)
    if [ -n "$detected_slurm_version" ]; then
        matching_tag=$(_version_to_tag "$detected_slurm_version")
        if [ -n "$matching_tag" ]; then
            CEDANA_PLUGINS_SLURM_WLM_VERSION="${CEDANA_PLUGINS_SLURM_WLM_VERSION}-${matching_tag}"
        else
            echo "Failed to find a matching SLURM tag for detected version $detected_slurm_version" >&2
            exit 1
        fi
    else
        echo "Failed to detect SLURM version for the slur/wlm plugin" >&2
        exit 1
    fi
fi

# slurm/tests is not built per-SLURM-version, so it only takes the plain
# version (e.g. "v0.9.291"), without the "-slurm-25-11-5-1" tag suffix. Only the
# last "-slurm-*" is stripped, as the version itself may contain "-slurm-"
# (e.g. a branch-based version like "feature/ced-2177-fix-x-in-slurm-slurm-25-11-5-1").
CEDANA_PLUGINS_SLURM_TESTS_VERSION="${CEDANA_PLUGINS_SLURM_WLM_VERSION%-slurm-*}"

# XXX: We always install the GPU plugin for now until auto-detection is added
PLUGINS=" \
    criu@$CEDANA_PLUGINS_CRIU_VERSION \
    slurm/wlm@$CEDANA_PLUGINS_SLURM_WLM_VERSION \
    slurm/tests@$CEDANA_PLUGINS_SLURM_TESTS_VERSION"

PLUGINS_TO_REMOVE=""
INSTALL_CSX=0
CSX_PATH="${CEDANA_PLUGINS_BIN_DIR}/csx"

if [ "$CEDANA_PLUGINS_GPU_VERSION" != "none" ]; then
    PLUGINS="$PLUGINS gpu@$CEDANA_PLUGINS_GPU_VERSION"
else
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE gpu"
fi

# Try to load values from /etc/cedana/config.json if they're not set in environment
if [[ -f "/etc/cedana/config.json" ]]; then
    if command -v jq &>/dev/null; then
        # Use jq if available
        [[ -z "${CEDANA_CHECKPOINT_DIR:-}" ]] && CEDANA_CHECKPOINT_DIR=$(jq -r '.checkpoint.dir // empty' /etc/cedana/config.json 2>/dev/null || true)
    else
        # Fallback to grep if jq is not available. Newlines are stripped so both
        # pretty-printed and minified JSON work, and the [^{}]* bound keeps the
        # match inside the "checkpoint" object.
        [[ -z "${CEDANA_CHECKPOINT_DIR:-}" ]] && CEDANA_CHECKPOINT_DIR=$(tr -d '\n' </etc/cedana/config.json | grep -oP '"checkpoint"\s*:\s*\{[^{}]*"dir"\s*:\s*"\K[^"]*' | head -1 || true)
    fi
else
    # avoid unbound var errors
    export CEDANA_CHECKPOINT_DIR="${CEDANA_CHECKPOINT_DIR:-}"
fi

# check if a storage plugin is required
if [[ "$CEDANA_CHECKPOINT_DIR" == cedana://* ]]; then
    PLUGINS="$PLUGINS storage/cedana@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/s3 storage/gcs"
elif [[ "$CEDANA_CHECKPOINT_DIR" == s3://* ]]; then
    PLUGINS="$PLUGINS storage/s3@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/gcs"
elif [[ "$CEDANA_CHECKPOINT_DIR" == gcs://* ]]; then
    PLUGINS="$PLUGINS storage/gcs@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3"
elif [[ "$CEDANA_CHECKPOINT_DIR" == csx://* ]]; then
    if [ "$CEDANA_CHECKPOINT_STREAMS" -gt 0 ]; then
        echo "Error: csx:// does not support streaming; set CEDANA_CHECKPOINT_STREAMS=0" >&2
        exit 1
    fi
    # The csx plugin is the CSX daemon itself, set up as a service below
    PLUGINS="$PLUGINS storage/csx@$CEDANA_PLUGINS_NATIVE_VERSION csx@$CEDANA_PLUGINS_CSX_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3 storage/gcs"
    # Only the nodes that checkpoint and restore run CSX. The controller still
    # gets the plugins, as it may be the one installing them for every node.
    if [ "${CEDANA_SLURM_NODE_ROLE:-}" = "worker" ]; then
        INSTALL_CSX=1
    fi
else
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3 storage/gcs"
fi

# check if streamer plugin is required
if [ "$CEDANA_CHECKPOINT_STREAMS" -gt 0 ]; then
    PLUGINS="$PLUGINS streamer@$CEDANA_PLUGINS_STREAMER_VERSION"
else
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE streamer"
fi

# A login node only runs sbatch, which loads spank_cedana.so from slurm/wlm
if [ "${CEDANA_SLURM_NODE_ROLE:-}" = "login" ]; then
    PLUGINS="slurm/wlm@$CEDANA_PLUGINS_SLURM_WLM_VERSION"
    PLUGINS_TO_REMOVE=""
fi

# Install all plugins
if [[ "$CEDANA_PLUGINS_BUILDS" != "local" ]]; then
    # A running CSX daemon keeps its binary busy, so it can't be replaced.
    # It is started again below.
    if [ "$INSTALL_CSX" = "1" ]; then
        if [ -d /run/systemd/system ]; then
            systemctl stop csx.service 2>/dev/null || true
        else
            pkill -x csx || true
        fi
    fi
    if [[ "$PLUGINS" != "" ]]; then
        # shellcheck disable=SC2086
        $APP_PATH plugin install $PLUGINS
    fi
    if [[ "$PLUGINS_TO_REMOVE" != "" ]]; then
        # shellcheck disable=SC2086
        "$APP_PATH" plugin remove $PLUGINS_TO_REMOVE 2>/dev/null || true
    fi
fi

# Nothing checkpoints or restores on a login node
if [ "${CEDANA_SLURM_NODE_ROLE:-}" != "login" ]; then
    # Improve streaming performance
    if ! echo 0 >/proc/sys/fs/pipe-user-pages-soft; then
        echo "Warning: Failed to set pipe-user-pages-soft to 0, streaming performance may be degraded" >&2
    fi
    if ! echo 4194304 >/proc/sys/fs/pipe-max-size; then
        echo "Warning: Failed to set pipe-max-size to 4194304, streaming performance may be degraded" >&2
    fi

    # Set CRIU capabilities, in case it's run as an unprivileged user
    CRIU_PATH="${CEDANA_PLUGINS_BIN_DIR}/criu"
    if [ -x "$CRIU_PATH" ]; then
        if command -v setcap &>/dev/null; then
            if ! setcap cap_checkpoint_restore,cap_sys_ptrace+eip "$CRIU_PATH"; then
                echo "Warning: Failed to set capabilities on $CRIU_PATH, CRIU may not work as an unprivileged user" >&2
            fi
        else
            echo "Warning: setcap not found, skipping capabilities setup for $CRIU_PATH, CRIU may not work as an unprivileged user" >&2
        fi
    fi
fi

#############
# Setup CSX #
#############

# Before the cedana daemon is started, so CSX is already there for it.
# Every CEDANA_CSX_* variable is passed on to the CSX daemon.
if [ "$INSTALL_CSX" = "1" ]; then
    if [ ! -x "$CSX_PATH" ]; then
        echo "Error: checkpoint directory is csx:// but there is no csx binary at $CSX_PATH" >&2
        exit 1
    fi
    # Needs a csx version that has --install-slurm
    "$CSX_PATH" --install-slurm
fi

##########################
# Setup SLURM/WLM plugin #
##########################

if [ -z "${CEDANA_SLURM_NODE_ROLE:-}" ]; then
    echo "Error: CEDANA_SLURM_NODE_ROLE must be set to controller, worker or login" >&2
    exit 1
fi

fuser -k -TERM "${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm" || true
sleep 5

${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm setup --node-role $CEDANA_SLURM_NODE_ROLE
