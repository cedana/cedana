#!/bin/bash
set -euo pipefail

# Load the binaries into the host's filesystem. The image's plugins go on the local search path, for
# install-plugins.sh to install the ones this node needs.
# Exported so --merge-config below records it; older charts don't set it.
export CEDANA_PLUGINS_LOCAL_SEARCH_PATH=${CEDANA_PLUGINS_LOCAL_SEARCH_PATH:-/var/lib/cedana/plugins}
cp --remove-destination "$APP_PATH" "/host/$APP_PATH"
mkdir -p "/host/$CEDANA_PLUGINS_LOCAL_SEARCH_PATH"
cp --remove-destination "$CEDANA_PLUGINS_LIB_DIR"/libcedana*.so "/host/$CEDANA_PLUGINS_LOCAL_SEARCH_PATH/"
# Local builds skip plugin install, so the daemon loads these from the lib dir directly.
if [[ ${CEDANA_PLUGINS_BUILDS:-} == local ]]; then
    cp --remove-destination "$CEDANA_PLUGINS_LIB_DIR"/libcedana*.so "/host/$CEDANA_PLUGINS_LIB_DIR/"
fi
cp --remove-destination "$CEDANA_PLUGINS_BIN_DIR"/*cedana* "/host/$CEDANA_PLUGINS_BIN_DIR/"

# The host can't resolve cluster DNS, so a .svc URL (an in-cluster spoke) goes in as its address.
# CEDANA_CONNECTION_URL wins over CEDANA_URL in the config, so rewrite the one in effect and set both.
url=${CEDANA_CONNECTION_URL:-${CEDANA_URL:-}}
host=$(sed -E 's#^[a-z]+://([^:/]+).*#\1#' <<<"$url")
if [[ $host == *.svc || $host == *.svc.* ]]; then
    ip=$(getent hosts "$host" | awk '{print $1; exit}')
    [[ -n $ip ]] || { echo "Cannot resolve $host" >&2; exit 1; }
    [[ $ip == *:* ]] && ip="[$ip]" # IPv6 literal in a URL
    export CEDANA_URL=${url/$host/$ip} CEDANA_CONNECTION_URL=${url/$host/$ip}
fi

# Re-initialize config since it's a fresh install
chroot /host "$APP_PATH" --merge-config version
