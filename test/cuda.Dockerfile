# syntax=docker/dockerfile:1.6

FROM nvidia/cuda:12.8.0-devel-ubuntu24.04 AS nccl-tests
ARG NCCL_VERSION=2.25.1-1+cuda12.8
# nccl-tests v2.18.3, pinned independently of the NCCL library version.
ARG NCCL_TESTS_COMMIT=f727aa2a540fef911de9d7bfd8852bc5d2c69815
RUN <<EOT
set -eux
apt-get update
apt-get install -y --no-install-recommends git ca-certificates libnccl-dev=${NCCL_VERSION} libnccl2=${NCCL_VERSION}
git init /opt/nccl-tests
cd /opt/nccl-tests
git fetch --depth 1 https://github.com/NVIDIA/nccl-tests.git ${NCCL_TESTS_COMMIT}
git checkout --detach FETCH_HEAD
make -j4 CUDA_HOME=/usr/local/cuda NCCL_HOME=/usr
EOT

FROM cedana/cedana-samples:cuda12.8-torch2.7 AS cedana-samples

FROM nvidia/cuda:12.8.0-base-ubuntu24.04
LABEL org.opencontainers.image.source https://github.com/cedana/cedana

ARG NCCL_VERSION=2.25.1-1+cuda12.8
ARG GO_VERSION=1.25.1
ARG KUBECTL_VERSION=1.33.0
ARG K9S_VERSION=latest
ARG CRUN_VERSION=1.28
ARG BATS_VERSION=1.14.0

# install packages
RUN <<EOT
set -eux
APT_PACKAGES="build-essential sudo wget git make curl libnftables1 libnl-3-dev libnet-dev lsof psmisc \
    pkg-config libbsd-dev containerd runc libcap-dev libgpgme-dev iptables iproute2 \
    libprotobuf-dev libprotobuf-c-dev protobuf-c-compiler \
    protobuf-compiler python3-protobuf software-properties-common \
    python3-pip \
    containerd zip unzip jq
"
apt-get update
for pkg in $APT_PACKAGES; do
    apt-get install -y --no-install-recommends $pkg || echo "failed to install $pkg" >&2
done
EOT

# install crun
RUN <<EOT
set -eux
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)
        CRUN_ARCH="amd64"
        ;;
    aarch64|arm64)
        CRUN_ARCH="arm64"
        ;;
    *)
        echo "Unsupported architecture for crun: $ARCH"
        exit 1
        ;;
esac
wget -q https://github.com/containers/crun/releases/download/${CRUN_VERSION}/crun-${CRUN_VERSION}-linux-"${CRUN_ARCH}" -O /usr/local/bin/crun
chmod +x /usr/local/bin/crun
EOT

# Install NVIDIA container toolkit
RUN <<EOT
apt-get install -y --no-install-recommends curl gnupg2
curl -fsSL https://nvidia.github.io/libnvidia-container/gpgkey | gpg --dearmor -o /usr/share/keyrings/nvidia-container-toolkit-keyring.gpg \
  && curl -s -L https://nvidia.github.io/libnvidia-container/stable/deb/nvidia-container-toolkit.list | \
    sed 's#deb https://#deb [signed-by=/usr/share/keyrings/nvidia-container-toolkit-keyring.gpg] https://#g' | \
    tee /etc/apt/sources.list.d/nvidia-container-toolkit.list
apt-get update
export NVIDIA_CONTAINER_TOOLKIT_VERSION=1.18.1-1
  apt-get install -y \
      nvidia-container-toolkit=${NVIDIA_CONTAINER_TOOLKIT_VERSION} \
      nvidia-container-toolkit-base=${NVIDIA_CONTAINER_TOOLKIT_VERSION} \
      libnvidia-container-tools=${NVIDIA_CONTAINER_TOOLKIT_VERSION} \
      libnvidia-container1=${NVIDIA_CONTAINER_TOOLKIT_VERSION}
EOT

RUN <<EOT
set -eux
apt-get update
# No libnvrtc: the GPU plugin ships its dedup hash kernel as PTX (CED-2688)
apt-get install -y --no-install-recommends libcufft-12-8
apt-get install -y --no-install-recommends libnccl2=${NCCL_VERSION}
ldconfig # apt does not update the loader cache
EOT

# install bats
# Ubuntu's bats (1.10) crashes its junit formatter when setup_suite fails
# ("file_count: unbound variable"), swallowing the failure output. Fixed in 1.13.
# Also predates bats_test_function (1.11), which cuda_samples.bats relies on.
RUN <<EOT
set -eux
apt-get install -y bats-assert bats-support bats-file
curl -fsSL https://github.com/bats-core/bats-core/archive/refs/tags/v${BATS_VERSION}.tar.gz | tar -xz -C /tmp
/tmp/bats-core-${BATS_VERSION}/install.sh /usr/local
rm -rf /tmp/bats-core-${BATS_VERSION}
EOT

# install rush
RUN <<EOT
set -eux
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)
        RUSH_ARCH="amd64"
        ;;
    aarch64|arm64)
        RUSH_ARCH="arm64"
        ;;
    *)
        echo "Unsupported architecture for rush: $ARCH"
        exit 1
        ;;
esac
wget https://github.com/shenwei356/rush/releases/latest/download/rush_linux_"${RUSH_ARCH}".tar.gz
tar -C /usr/local/bin -xzf rush_linux_"${RUSH_ARCH}".tar.gz rush
rm rush_linux_"${RUSH_ARCH}".tar.gz
EOT

# install go
RUN <<EOT
set -eux
if [ $(uname -m) = "aarch64" ]; then
    ARCH=arm64
elif [ $(uname -m) = "x86_64" ]; then
    ARCH=amd64
else
    echo "Unsupported architecture: $(uname -m)"
    exit 1
fi
wget https://go.dev/dl/go${GO_VERSION}.linux-${ARCH}.tar.gz
rm -rf /usr/local/go
tar -C /usr/local -xzf go${GO_VERSION}.linux-${ARCH}.tar.gz
ln -s /usr/local/go/bin/go /usr/local/bin/go
rm go${GO_VERSION}.linux-${ARCH}.tar.gz
EOT

# install kubectl
RUN <<EOT
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)
        KC_ARCH="amd64"
        ;;
    aarch64|arm64)
        KC_ARCH="arm64"
        ;;
    *)
        error_log "Unsupported architecture for kubectl: $ARCH"
        return 1
        ;;
esac
curl -LO https://dl.k8s.io/release/v${KUBECTL_VERSION}/bin/linux/${KC_ARCH}/kubectl
install -m 0755 kubectl /usr/local/bin/kubectl
rm -f kubectl
EOT

# install helm
RUN <<EOT
curl -fsSL -o /tmp/get_helm.sh https://raw.githubusercontent.com/helm/helm/main/scripts/get-helm-3
chmod 700 /tmp/get_helm.sh
/tmp/get_helm.sh
rm -f /tmp/get_helm.sh
EOT

# install k9s
RUN <<EOT
ARCH=$(uname -m)
case "$ARCH" in
    x86_64)
        K9S_ARCH="amd64"
        ;;
    aarch64|arm64)
        K9S_ARCH="arm64"
        ;;
    *)
        error_log "Unsupported architecture for k9s: $ARCH"
        return 1
        ;;
esac
wget https://github.com/derailed/k9s/releases/${K9S_VERSION}/download/k9s_linux_"${K9S_ARCH}".deb -O /tmp/k9s.deb
apt install -y /tmp/k9s.deb
rm -f /tmp/k9s.deb
EOT

# install docker-cli
RUN <<EOT
mkdir -m 0755 -p /etc/apt/keyrings
curl -fsSL https://download.docker.com/linux/ubuntu/gpg | gpg --dearmor -o /etc/apt/keyrings/docker.gpg
echo \
  "deb [arch=$(dpkg --print-architecture) signed-by=/etc/apt/keyrings/docker.gpg] https://download.docker.com/linux/ubuntu \
  $(lsb_release -cs) stable" | tee /etc/apt/sources.list.d/docker.list > /dev/null
apt update && apt install -y docker-ce-cli
EOT

# Install ansible (for SLURM cluster provisioning)
RUN <<EOT
set -eux
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ansible python3-docker
ansible-galaxy collection install community.docker
EOT

# Configure containerd
RUN <<'EOT'
mkdir -p /etc/containerd
cat > /etc/containerd/config.toml <<'CONFIG'
version = 2
snapshotter = "native"

[plugins]
  [plugins."io.containerd.grpc.v1.cri"]
    disable_tcp_service = true
    stream_server_address = "127.0.0.1"
    stream_server_port = "0"
    enable_selinux = false
    sandbox_image = "registry.k8s.io/pause:3.8"

    [plugins."io.containerd.grpc.v1.cri".containerd]
      snapshotter = "native"
      default_runtime_name = "runc"

      [plugins."io.containerd.grpc.v1.cri".containerd.runtimes]
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.runc]
          runtime_type = "io.containerd.runc.v2"
        [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.crun]
          runtime_type = "io.containerd.runc.v2"
          [plugins."io.containerd.grpc.v1.cri".containerd.runtimes.crun.options]
            BinaryName = "crun"
CONFIG
nvidia-ctk runtime configure --runtime=containerd
EOT

# Install and configure podman
RUN <<'EOT'
set -eux
apt-get update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends podman
mkdir -p /etc/containers
# NOTE: overlay can't be nested in the test container's overlay root, so use
# vfs (same reason containerd uses the native snapshotter above)
cat > /etc/containers/storage.conf <<'CONFIG'
[storage]
driver = "vfs"
runroot = "/run/containers/storage"
graphroot = "/var/lib/containers/storage"
CONFIG
cat > /etc/containers/containers.conf <<'CONFIG'
[containers]
log_driver = "k8s-file"

[engine]
cgroup_manager = "cgroupfs"
events_logger = "file"

[engine.runtimes]
crun = ["/usr/local/bin/crun"]
CONFIG
EOT

# copy cedana-samples
COPY --from=cedana-samples /app /cedana-samples
COPY --from=nccl-tests /opt/nccl-tests/build/*_perf /opt/nccl-tests/

VOLUME ["/src"]
WORKDIR /src
RUN git config --global --add safe.directory `pwd`

CMD []
