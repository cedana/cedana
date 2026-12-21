# shellcheck shell=bash
# script utils

export APP_NAME="cedana"
export APP_PATH=/usr/local/bin/$APP_NAME
export CEDANA_PLUGINS_LIB_DIR=${CEDANA_PLUGINS_LIB_DIR:-"/usr/local/lib/"}
export CEDANA_PLUGINS_BIN_DIR=${CEDANA_PLUGINS_BIN_DIR:-"/usr/local/bin/"}
export LOG_PATH="/var/log/$APP_NAME-daemon.log"
export SERVICE_FILE="/etc/systemd/system/$APP_NAME.service"

USER=$(whoami)
export USER

ENV=${ENV:-"production"}
if [ -f /.dockerenv ]; then
    ENV="docker"
fi
export ENV
