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
    for vendor in /sys/bus/pci/devices/*/vendor; do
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

# If gpu driver present then add gpu plugin
# NOTE: This is no longer used to conditionally add the gpu plugin, but we still
# log the driver version here for informational purposes.
echo "Checking for NVIDIA GPU presence..."
if [ -d /proc/driver/nvidia/gpus/ ]; then
    if [ ! -d /run/driver/nvidia ]; then
        # Check if the NVIDIA driver is installed by checking the version
        # as nvidia-smi is not installed by GPU Operator
        if [ -r /proc/driver/nvidia/version ] || command -v nvidia-smi >/dev/null 2>&1; then
            echo "Detected NVIDIA GPU! Ensuring CUDA drivers are installed..."
            if command -v nvidia-smi >/dev/null 2>&1; then
                echo "Driver version is $(nvidia-smi --query-gpu=driver_version --format=csv,noheader)"
            fi
            if /sbin/ldconfig -p | grep -q libcuda.so.1; then
                echo "CUDA driver library found!"
            else
                echo "WARNING: CUDA driver library (libcuda.so.1) not found in ldconfig cache" >&2
                # Configure dynamic linker for NVIDIA libraries on the GPU K8 host
                nvidia_lib_path="/run/nvidia/driver/usr/lib/x86_64-linux-gnu"
                if [ -d "$nvidia_lib_path" ]; then
                    echo "NVIDIA driver libraries detected, checking ldconfig configuration ..."
                    if [ ! -f "/etc/ld.so.conf.d/nvidia.conf" ] || ! grep -qxF "$nvidia_lib_path" "/etc/ld.so.conf.d/nvidia.conf" 2>/dev/null; then
                        echo "Adding ldconfig path: $nvidia_lib_path"
                        echo "$nvidia_lib_path" >>/etc/ld.so.conf.d/nvidia.conf
                        if ! /sbin/ldconfig; then
                            echo "Failed to update ldconfig cache."
                        fi
                        echo "ldconfig has been set successfully!"
                    else
                        echo "NVIDIA ldconfig path has already been configured."
                    fi
                fi
            fi
        fi
    else
        echo "Detected NVIDIA GPU with GPU Operator layout at /run/driver/nvidia"
        echo "Bind mounting /dev/shm to /run/driver/nvidia/dev/shm..."
        # Bind mount /dev/shm to /run/driver/nvidia/dev/shm
        # This is required for the gpu-controller to work when chrooted into /run/driver/nvidia
        mount --rbind /dev/shm /run/driver/nvidia/dev/shm
        echo "Entering chroot at /run/driver/nvidia to inspect driver..."
        chroot /run/driver/nvidia bash -c <<'END_CHROOT'
            echo "Nvidia Driver version is $(nvidia-smi --query-gpu=driver_version --format=csv,noheader)"
            if /sbin/ldconfig -p | grep -q libcuda.so.1; then
                echo "CUDA driver library found!"
            else
                echo "WARNING: CUDA driver library (libcuda.so.1) not found in chroot ldconfig cache" >&2
            fi
END_CHROOT
        echo "Exited chroot"
    fi
else
    echo "No NVIDIA GPU detected (/proc/driver/nvidia/gpus/ not present), skipping GPU driver check"
fi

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
