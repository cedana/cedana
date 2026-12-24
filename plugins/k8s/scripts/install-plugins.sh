#!/bin/bash
set -euo pipefail

CEDANA_PLUGINS_BUILDS=${CEDANA_PLUGINS_BUILDS:-"release"}
CEDANA_PLUGINS_NATIVE_VERSION=${CEDANA_PLUGINS_NATIVE_VERSION:-"latest"}
CEDANA_PLUGINS_CRIU_VERSION=${CEDANA_PLUGINS_CRIU_VERSION:-"latest"}
CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION=${CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION:-"latest"}
CEDANA_PLUGINS_GPU_VERSION=${CEDANA_PLUGINS_GPU_VERSION:-"latest"}
CEDANA_PLUGINS_STREAMER_VERSION=${CEDANA_PLUGINS_STREAMER_VERSION:-"latest"}
CEDANA_PLUGINS_CRIU_NVIDIA_DEV=${CEDANA_PLUGINS_CRIU_NVIDIA_DEV:-"true"}
CEDANA_PLUGINS_CRIU_INFINIBAND=${CEDANA_PLUGINS_CRIU_INFINIBAND:-"true"}
CEDANA_CHECKPOINT_DIR=${CEDANA_CHECKPOINT_DIR:-"/tmp"}
CEDANA_CHECKPOINT_STREAMS=${CEDANA_CHECKPOINT_STREAMS:-0}

# Where the host shows its PCI devices and its NVIDIA driver. A test sets them to fake paths.
PCI_DEVICES_DIR=${PCI_DEVICES_DIR:-/sys/bus/pci/devices}
NVIDIA_PROC_GPUS=${NVIDIA_PROC_GPUS:-/proc/driver/nvidia/gpus}
NVIDIA_CHROOT_DIR=${NVIDIA_CHROOT_DIR:-/run/driver/nvidia}
NVIDIA_OPERATOR_LIBS=${NVIDIA_OPERATOR_LIBS:-/run/nvidia/driver/usr/lib/x86_64-linux-gnu}
NVIDIA_VALIDATIONS=${NVIDIA_VALIDATIONS:-/run/nvidia/validations}
LDCONFIG=${LDCONFIG:-/sbin/ldconfig}

# The CRIU plugins install to /usr/lib/criu, which is on the read-only root of Container-Optimized
# OS: no CRIU plugins there. They serve NVIDIA GPUs and InfiniBand.
if [ "${HOST_OS_ID:-}" = cos ]; then
    echo "Container-Optimized OS: /usr/lib/criu is read-only, no CRIU nvidia-dev and infiniband plugins"
    CEDANA_PLUGINS_CRIU_NVIDIA_DEV=false
    CEDANA_PLUGINS_CRIU_INFINIBAND=false
fi

echo "Starting cedana plugin setup"
echo "Config: BUILDS=$CEDANA_PLUGINS_BUILDS NATIVE=$CEDANA_PLUGINS_NATIVE_VERSION CRIU=$CEDANA_PLUGINS_CRIU_VERSION CONTAINERD_RUNTIME=$CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION GPU=$CEDANA_PLUGINS_GPU_VERSION STREAMER=$CEDANA_PLUGINS_STREAMER_VERSION"
echo "Config: CHECKPOINT_DIR=$CEDANA_CHECKPOINT_DIR CHECKPOINT_STREAMS=$CEDANA_CHECKPOINT_STREAMS"
echo "Config: CRIU_NVIDIA_DEV=$CEDANA_PLUGINS_CRIU_NVIDIA_DEV CRIU_INFINIBAND=$CEDANA_PLUGINS_CRIU_INFINIBAND"

# XXX: We always install the GPU plugin because the race w/ gpu-operator (if the cluster is using it)
# is not worth defending against. In any case, the resources check on using gpus in the yaml will prevent
# a GPU pod from being scheduled.
PLUGINS=" \
    criu@$CEDANA_PLUGINS_CRIU_VERSION \
    containerd/runtime-runc@$CEDANA_PLUGINS_CONTAINERD_RUNTIME_VERSION \
    containerd@$CEDANA_PLUGINS_NATIVE_VERSION \
    runc@$CEDANA_PLUGINS_NATIVE_VERSION"

PLUGINS_TO_REMOVE=""

# A node whose PCI bus has no NVIDIA device (vendor 0x10de), such as a TPU node, gets no GPU
# plugin: on Container-Optimized OS its controller cannot load libstdc++, and the full health
# check then fails. The PCI vendor is there before any driver, so this does not race the GPU
# Operator. A host with no PCI bus in /sys keeps the GPU plugin.
has_no_nvidia_pci() {
    local vendor found=false
    for vendor in "$PCI_DEVICES_DIR"/*/vendor; do
        [ -r "$vendor" ] || continue
        found=true
        [ "$(cat "$vendor")" = 0x10de ] && return 1
    done
    [ "$found" = true ]
}
if [ "$CEDANA_PLUGINS_GPU_VERSION" != "none" ] && has_no_nvidia_pci; then
    echo "No NVIDIA PCI device on this node, no GPU plugin"
    CEDANA_PLUGINS_GPU_VERSION=none
fi

# nvidia_driver_layout prints where the loaded NVIDIA driver keeps libcuda.so.1: "chroot"
# (the linker cache of $NVIDIA_CHROOT_DIR, the GPU Operator's driver container), "ldconfig" (the
# linker cache of the host) or "operator" ($NVIDIA_OPERATOR_LIBS, not in the linker cache yet). It
# returns 1 while the driver or the library is not there.
nvidia_driver_layout() {
    [ -d "$NVIDIA_PROC_GPUS" ] || return 1
    # The driver root is there before its driver container has installed the libraries: ask the
    # linker cache of the root itself. It has no working ldconfig while it is unfinished.
    # grep reads all of its input: with -q, ldconfig gets a SIGPIPE and pipefail fails the check
    if [ -d "$NVIDIA_CHROOT_DIR" ] &&
        chroot "$NVIDIA_CHROOT_DIR" /sbin/ldconfig -p 2>/dev/null | grep libcuda.so.1 >/dev/null; then
        echo chroot
    elif "$LDCONFIG" -p | grep libcuda.so.1 >/dev/null; then
        echo ldconfig
    elif [ -e "$NVIDIA_OPERATOR_LIBS/libcuda.so.1" ]; then
        echo operator
    else
        return 1
    fi
}

# nvidia_operator_settled reports whether the GPU Operator, when it runs on the node, has finished
# with containerd: its toolkit adds the nvidia runtime and restarts containerd after the driver
# loads, and a restart of containerd by this setup meanwhile breaks the Operator's startup (seen
# on GKE). The Operator writes toolkit-ready once the toolkit works. With no validations directory
# there is no Operator to wait for.
nvidia_operator_settled() {
    [ ! -d "$NVIDIA_VALIDATIONS" ] || [ -e "$NVIDIA_VALIDATIONS/toolkit-ready" ]
}

# wait_for_nvidia_driver waits up to CEDANA_GPU_DRIVER_WAIT_SECONDS for the driver, and for the
# GPU Operator to finish with containerd. A node that an
# autoscaler adds runs this script before the driver installer finishes, and a GPU plugin
# installed with no driver fails its health check. Unset or 0: no wait, as before.
wait_for_nvidia_driver() {
    local max_wait="${CEDANA_GPU_DRIVER_WAIT_SECONDS:-0}" waited=0
    [ "$max_wait" -gt 0 ] || return 0
    until nvidia_driver_layout >/dev/null && nvidia_operator_settled; do
        if [ "$waited" -ge "$max_wait" ]; then
            if nvidia_driver_layout >/dev/null; then
                echo "ERROR: NVIDIA driver present, but the GPU Operator toolkit not ready after ${max_wait}s" >&2
                return 1
            fi
            echo "ERROR: NVIDIA device present, but no driver with libcuda.so.1 after ${max_wait}s" >&2
            return 1
        fi
        sleep 5
        waited=$((waited + 5))
    done
    echo "NVIDIA driver ready after ${waited}s ($(nvidia_driver_layout))"
}

# A node with no NVIDIA device has no driver to wait for.
if [ "$CEDANA_PLUGINS_GPU_VERSION" != "none" ]; then
    wait_for_nvidia_driver || exit 1
fi

if [ "$CEDANA_PLUGINS_GPU_VERSION" != "none" ]; then
    echo "GPU plugin enabled (version=$CEDANA_PLUGINS_GPU_VERSION), adding to install list"
    PLUGINS="$PLUGINS gpu@$CEDANA_PLUGINS_GPU_VERSION"
else
    echo "GPU plugin disabled (CEDANA_PLUGINS_GPU_VERSION=none), marking for removal"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE gpu"
fi

# The tpu plugin comes only from a plugins image, which the init container copies to the local
# search path. Install it when 1 directory there has both files, else remove an old copy.
tpu_found=false
IFS=: read -ra search_dirs <<<"${CEDANA_PLUGINS_LOCAL_SEARCH_PATH:-}"
for dir in "${search_dirs[@]}"; do
    if [ -n "$dir" ] && [ -f "$dir/libcedana-pjrt.so" ] && [ -f "$dir/cedana-pjrt-worker" ]; then
        tpu_found=true
    fi
done
if [ "$tpu_found" = true ]; then
    echo "TPU plugin found in the local search path, adding to install list"
    PLUGINS="$PLUGINS tpu"
else
    echo "TPU plugin not in the local search path, marking for removal"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE tpu"
fi

if [ "$CEDANA_PLUGINS_CRIU_NVIDIA_DEV" = "true" ]; then
    echo "CRIU nvidia-dev plugin enabled, adding to install list"
    PLUGINS="$PLUGINS criu/nvidia-dev@$CEDANA_PLUGINS_CRIU_VERSION"
else
    echo "CRIU nvidia-dev plugin disabled (CEDANA_PLUGINS_CRIU_NVIDIA_DEV=$CEDANA_PLUGINS_CRIU_NVIDIA_DEV), marking for removal"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE criu/nvidia-dev"
fi

if [ "$CEDANA_PLUGINS_CRIU_INFINIBAND" = "true" ]; then
    echo "CRIU infiniband plugin enabled, adding to install list"
    PLUGINS="$PLUGINS criu/infiniband@$CEDANA_PLUGINS_CRIU_VERSION"
else
    echo "CRIU infiniband plugin disabled (CEDANA_PLUGINS_CRIU_INFINIBAND=$CEDANA_PLUGINS_CRIU_INFINIBAND), marking for removal"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE criu/infiniband"
fi

# check if a storage plugin is required
echo "Determining storage plugin from CEDANA_CHECKPOINT_DIR=$CEDANA_CHECKPOINT_DIR..."
if [[ "$CEDANA_CHECKPOINT_DIR" == cedana://* ]]; then
    echo "Cedana storage backend detected, adding storage/cedana plugin"
    PLUGINS="$PLUGINS storage/cedana@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/s3 storage/gcs storage/csx"
elif [[ "$CEDANA_CHECKPOINT_DIR" == s3://* ]]; then
    echo "S3 storage backend detected, adding storage/s3 plugin"
    PLUGINS="$PLUGINS storage/s3@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/gcs storage/csx"
elif [[ "$CEDANA_CHECKPOINT_DIR" == gcs://* ]]; then
    echo "GCS storage backend detected, adding storage/gcs plugin"
    PLUGINS="$PLUGINS storage/gcs@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3 storage/csx"
elif [[ "$CEDANA_CHECKPOINT_DIR" == csx://* ]]; then
    echo "CSX storage backend detected, adding storage/csx plugin"
    PLUGINS="$PLUGINS storage/csx@$CEDANA_PLUGINS_NATIVE_VERSION"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3 storage/gcs"
else
    echo "Local storage backend detected, no storage plugin needed"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE storage/cedana storage/s3 storage/gcs storage/csx"
fi

# check if streamer plugin is required
echo "Checking streamer plugin (CEDANA_CHECKPOINT_STREAMS=$CEDANA_CHECKPOINT_STREAMS)..."
if [ "$CEDANA_CHECKPOINT_STREAMS" -gt 0 ]; then
    echo "Streaming enabled, adding streamer@$CEDANA_PLUGINS_STREAMER_VERSION plugin"
    PLUGINS="$PLUGINS streamer@$CEDANA_PLUGINS_STREAMER_VERSION"
else
    echo "Streaming disabled, marking streamer for removal"
    PLUGINS_TO_REMOVE="$PLUGINS_TO_REMOVE streamer"
fi

echo "Plugins to install:$PLUGINS"
echo "Plugins to remove: $PLUGINS_TO_REMOVE"

# nvidia_chroot_check logs the driver of the GPU Operator's driver container.
nvidia_chroot_check() {
    echo "Detected NVIDIA GPU with GPU Operator layout at $NVIDIA_CHROOT_DIR"
    echo "Bind mounting /dev/shm to $NVIDIA_CHROOT_DIR/dev/shm..."
    # Bind mount /dev/shm to /run/driver/nvidia/dev/shm
    # This is required for the gpu-controller to work when chrooted into /run/driver/nvidia
    mount --rbind /dev/shm "$NVIDIA_CHROOT_DIR/dev/shm"
    echo "Entering chroot at $NVIDIA_CHROOT_DIR to inspect driver..."
    chroot "$NVIDIA_CHROOT_DIR" bash -c <<'END_CHROOT'
            echo "Nvidia Driver version is $(nvidia-smi --query-gpu=driver_version --format=csv,noheader)"
            if /sbin/ldconfig -p | grep -q libcuda.so.1; then
                echo "CUDA driver library found!"
            else
                echo "WARNING: CUDA driver library (libcuda.so.1) not found in chroot ldconfig cache" >&2
            fi
END_CHROOT
    echo "Exited chroot"
}

# nvidia_add_ldconfig_path puts the NVIDIA driver libraries of the GPU K8 host in the linker cache.
nvidia_add_ldconfig_path() {
    local nvidia_lib_path="$1"
    echo "WARNING: CUDA driver library (libcuda.so.1) not found in ldconfig cache" >&2
    echo "NVIDIA driver libraries detected, checking ldconfig configuration ..."
    if [ ! -f "/etc/ld.so.conf.d/nvidia.conf" ] || ! grep -qxF "$nvidia_lib_path" "/etc/ld.so.conf.d/nvidia.conf" 2>/dev/null; then
        echo "Adding ldconfig path: $nvidia_lib_path"
        echo "$nvidia_lib_path" >>/etc/ld.so.conf.d/nvidia.conf
        if ! "$LDCONFIG"; then
            echo "Failed to update ldconfig cache."
        fi
        echo "ldconfig has been set successfully!"
    else
        echo "NVIDIA ldconfig path has already been configured."
    fi
}

# nvidia_log_driver_version logs the driver version when nvidia-smi is on the host: the GPU
# Operator does not install it there.
nvidia_log_driver_version() {
    echo "Detected NVIDIA GPU! Ensuring CUDA drivers are installed..."
    if command -v nvidia-smi >/dev/null 2>&1; then
        echo "Driver version is $(nvidia-smi --query-gpu=driver_version --format=csv,noheader)"
    fi
}

# NOTE: This is no longer used to conditionally add the gpu plugin, but we still
# log the driver version here for informational purposes.
echo "Checking for NVIDIA GPU presence..."
case "$(nvidia_driver_layout || true)" in
chroot)
    nvidia_chroot_check
    ;;
ldconfig)
    nvidia_log_driver_version
    echo "CUDA driver library found!"
    ;;
operator)
    nvidia_log_driver_version
    nvidia_add_ldconfig_path "$NVIDIA_OPERATOR_LIBS"
    ;;
*)
    echo "No NVIDIA driver with libcuda.so.1 found, skipping GPU driver check"
    ;;
esac

# Install all plugins
echo "Plugin build mode: $CEDANA_PLUGINS_BUILDS"
if [[ "$CEDANA_PLUGINS_BUILDS" != "local" ]]; then
    if [[ "$PLUGINS" != "" ]]; then
        echo "Installing plugins:$PLUGINS"
        # shellcheck disable=SC2086
        $APP_PATH plugin install $PLUGINS
        echo "Plugin installation complete"
    else
        echo "No plugins to install"
    fi
    if [[ "$PLUGINS_TO_REMOVE" != "" ]]; then
        echo "Removing plugins: $PLUGINS_TO_REMOVE"
        # shellcheck disable=SC2086
        "$APP_PATH" plugin remove $PLUGINS_TO_REMOVE 2>/dev/null || true
        echo "Plugin removal complete"
    else
        echo "No plugins to remove"
    fi
else
    echo "Local build mode detected, skipping plugin install/remove"
fi

# Container-Optimized OS has no shared libraries for CRIU. A plugins image carries them in
# criu-deps/ of the local search path, which is on the noexec /var. criu finds them through its
# RUNPATH $ORIGIN/../lib/criu-deps, so they go to criu-deps/ of the plugin library directory,
# beside the bin/ directory of criu. Ubuntu gets them from its packages (install-deps.sh).
if [ "${HOST_OS_ID:-}" = cos ] && [[ "$CEDANA_PLUGINS_BUILDS" != "local" ]]; then
    criu_deps=""
    IFS=: read -ra search_dirs <<<"${CEDANA_PLUGINS_LOCAL_SEARCH_PATH:-}"
    for dir in "${search_dirs[@]}"; do
        if [ -n "$dir" ] && [ -d "$dir/criu-deps" ]; then
            criu_deps="$dir/criu-deps"
        fi
    done
    if [ -n "$criu_deps" ]; then
        echo "Copying the CRIU libraries of $criu_deps to ${CEDANA_PLUGINS_LIB_DIR%/}/criu-deps"
        rm -rf "${CEDANA_PLUGINS_LIB_DIR:?}/criu-deps"
        mkdir -p "$CEDANA_PLUGINS_LIB_DIR"
        cp -a "$criu_deps" "${CEDANA_PLUGINS_LIB_DIR%/}/criu-deps"
    else
        echo "WARNING: no criu-deps/ in the local search path, CRIU may miss shared libraries" >&2
    fi
fi

# Improve streaming performance
echo "Configuring pipe settings for streaming performance..."
echo 0 >/proc/sys/fs/pipe-user-pages-soft # change pipe pages soft limit to unlimited
echo 4194304 >/proc/sys/fs/pipe-max-size  # change pipe max size to 4MiB
echo "pipe-user-pages-soft=$(cat /proc/sys/fs/pipe-user-pages-soft) pipe-max-size=$(cat /proc/sys/fs/pipe-max-size)"
