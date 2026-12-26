#!/bin/bash
set -euo pipefail

"${CEDANA_PLUGINS_BIN_DIR}"/cedana-slurm cleanup || true

# Programs that aren't this machine's to remove: they are on storage it shares with the node that runs
# the spoke, whose install leaves a cedana-install.* beside them, or were put there by other means.
SHARED=${CEDANA_SLURM_SKIP_PLUGIN_INSTALL:-0}

# On the spoke's node: the cluster removes itself from Cedana Cloud with its enrollment token (best
# effort, at most 10 seconds; its usage stays), then the spoke goes with its data, except the
# cluster's id and usage key: installed again here with the same token, the cluster enrolls again as
# itself. Cedana Cloud refuses that token from another id. To remove them for good:
# rm -rf /var/lib/cedana-spoke
SPOKE_UNIT=/etc/systemd/system/cedana-spoke.service
if [[ ! -f "$SPOKE_UNIT" ]]; then
    ! compgen -G '/usr/local/bin/cedana-install.*' >/dev/null || SHARED=1
else
    systemctl disable --now cedana-spoke.service || true # first: a running spoke would enroll the cluster again
    if [[ -s /etc/cedana/enrollment-token ]]; then
        cloud=$(grep -o -- '--cloud=[^ ]*' "$SPOKE_UNIT" | cut -d= -f2- || true)
        /usr/local/sbin/cedana-spoke deregister --platform=slurm ${cloud:+--cloud="$cloud"} \
            --enrollment-token-file=/etc/cedana/enrollment-token || true
    fi
    rm -f "$SPOKE_UNIT"
    systemctl daemon-reload || true
    rm -rf /usr/local/sbin/cedana-spoke /usr/local/share/cedana-ui
    find /var/lib/cedana-spoke -mindepth 1 -maxdepth 1 ! -name cluster-id ! -name usage.key -exec rm -rf {} + || true
fi

# Remove config
rm -rf /etc/cedana /var/lib/cedana-slurm
rm -f /var/lib/cedana/plugins-* # what is noted of its plugins

# Remove temporary files and logs
rm -rf /var/log/*cedana*
find /tmp -maxdepth 1 -name '*cedana*' -user root -exec rm -rf {} + || true # not what users keep there
rm -rf /run/*cedana*
rm -rf /dev/shm/*cedana*

# Remove all binaries and libraries from the host's filesystem
if [[ "$SHARED" != 1 ]]; then
    rm -f "${CEDANA_PLUGINS_LIB_DIR}"/*cedana*
    rm -f /usr/local/bin/*cedana* "${CEDANA_PLUGINS_BIN_DIR}"/*cedana*
    rm -f "${CEDANA_PLUGINS_BIN_DIR}/criu" "${CEDANA_PLUGINS_BIN_DIR}/test-preemption.sh" # the criu and slurm/tests plugins
fi
