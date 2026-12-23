# script utils

export APP_NAME="cedana"

# The host is at /host in the container of the k8s helper, and at / in a chroot to it or on a node
HOST_OS_RELEASE=/etc/os-release
if [ -f /host/etc/os-release ]; then
    HOST_OS_RELEASE=/host/etc/os-release
fi
# shellcheck source=/dev/null
HOST_OS_ID=$( (. "$HOST_OS_RELEASE" && echo "${ID:-}") 2>/dev/null || true)
export HOST_OS_ID

if [ "$HOST_OS_ID" = cos ]; then
    # Container-Optimized OS: / is read-only, and /home, /var and /tmp are noexec, except
    # /home/kubernetes/bin, which GKE mounts with exec
    export CEDANA_HOST_DIR=/home/kubernetes/bin/$APP_NAME
    export APP_PATH=$CEDANA_HOST_DIR/bin/$APP_NAME
    export CEDANA_PLUGINS_LIB_DIR=${CEDANA_PLUGINS_LIB_DIR:-"$CEDANA_HOST_DIR/lib/"}
    export CEDANA_PLUGINS_BIN_DIR=${CEDANA_PLUGINS_BIN_DIR:-"$CEDANA_HOST_DIR/bin/"}
else
    export APP_PATH=/usr/local/bin/$APP_NAME
    export CEDANA_PLUGINS_LIB_DIR=${CEDANA_PLUGINS_LIB_DIR:-"/usr/local/lib/"}
    export CEDANA_PLUGINS_BIN_DIR=${CEDANA_PLUGINS_BIN_DIR:-"/usr/local/bin/"}
fi
export LOG_PATH="/var/log/$APP_NAME-daemon.log"
export SERVICE_FILE="/etc/systemd/system/$APP_NAME.service"

USER=$(whoami)
export USER

ENV=${ENV:-"production"}
if [ -f /.dockerenv ]; then
    ENV="docker"
fi
export ENV

RED='\033[0;31m'
GREEN='\033[0;32m'
YELLOW='\033[1;33m'
NC='\033[0m'

log_info() { echo -e "${GREEN}[INFO]${NC} $1"; }
log_warn() { echo -e "${YELLOW}[WARN]${NC} $1"; }
log_error() { echo -e "${RED}[ERROR]${NC} $1" >&2; }
