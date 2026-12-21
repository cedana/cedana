#!/bin/bash
set -euo pipefail

"${CEDANA_PLUGINS_BIN_DIR}"/cedana-slurm cleanup || true

# On the spoke's node: the cluster removes itself from Cedana Cloud with its enrollment token (best
# effort, at most 10 seconds; its usage stays, and installed again with the same token it enrolls
# again), then the spoke goes.
SPOKE_UNIT=/etc/systemd/system/cedana-spoke.service
if [[ -f "$SPOKE_UNIT" ]]; then
    if [[ -s /etc/cedana/enrollment-token ]]; then
        cloud=$(grep -o -- '--cloud=[^ ]*' "$SPOKE_UNIT" | cut -d= -f2- || true)
        /usr/local/sbin/cedana-spoke deregister --platform=slurm ${cloud:+--cloud="$cloud"} \
            --enrollment-token-file=/etc/cedana/enrollment-token || true
    fi
    systemctl disable --now cedana-spoke.service || true
    rm -f "$SPOKE_UNIT"
    systemctl daemon-reload || true
    rm -rf /usr/local/sbin/cedana-spoke /usr/local/share/cedana-ui /var/lib/cedana-spoke
fi

# Remove config
rm -rf /etc/cedana

# Remove temporary files and logs
rm -rf /var/log/*cedana*
rm -rf /tmp/*cedana*
rm -rf /run/*cedana*
rm -rf /dev/shm/*cedana*

# Remove all binaries and libraries from the host's filesystem
rm -f /usr/local/lib/*cedana*
rm -f /usr/local/bin/*cedana*
