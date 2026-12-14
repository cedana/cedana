#!/bin/bash
set -euo pipefail

${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm cleanup || true

# CSX is only there when the checkpoint directory is csx://. This stops its
# service and removes its unit file, env file, log and binary.
CSX_PATH="${CEDANA_PLUGINS_BIN_DIR}/csx"
if [ -x "$CSX_PATH" ]; then
    "$CSX_PATH" --uninstall-slurm || echo "Warning: csx --uninstall-slurm failed, continuing" >&2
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
