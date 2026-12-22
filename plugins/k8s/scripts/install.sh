#!/bin/bash
set -euo pipefail

# A release picked in the cluster (CEDANA_RELEASE) brings its own cedana, which the helper has
# already put on the host, and its own plugins, the k8s one included (install-plugins.sh).
# Otherwise the helper image's are loaded into the host's filesystem.
if [ -z "${CEDANA_RELEASE:-}" ]; then
    cp --remove-destination "$APP_PATH" /host/"$APP_PATH"
    cp --remove-destination "$CEDANA_PLUGINS_LIB_DIR"/libcedana*.so /host/"$CEDANA_PLUGINS_LIB_DIR"/
    cp --remove-destination "$CEDANA_PLUGINS_BIN_DIR"/*cedana* /host/"$CEDANA_PLUGINS_BIN_DIR"/
fi

# Re-initialize config since it's a fresh install
chroot /host "$APP_PATH" --merge-config version
# It holds the token of the node's door, and any storage credentials: root's alone
chmod 0600 /host/etc/cedana/config.json
