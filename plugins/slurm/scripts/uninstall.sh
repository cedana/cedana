#!/bin/bash
set -euo pipefail

# Propagate cedana-slurm cleanup refusal (e.g., active SLURM jobs detected) so
# uninstall never deletes binaries/config out from under a running job.
if [ -x "${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm" ]; then
    "${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm" cleanup
fi

# Remove config
rm -rf /etc/cedana

# Remove temporary files and logs, preserving /run/cedana/apptainer-setup.lock
# inode so concurrent outer flock transactions stay serialized on the same inode.
rm -rf /var/log/*cedana*
rm -rf /tmp/*cedana*
if [ -d /run/cedana ]; then
    find /run/cedana -mindepth 1 ! -name 'apptainer-setup.lock' -exec rm -rf {} + 2>/dev/null || true
fi
for entry in /run/*cedana*; do
    [ -e "$entry" ] || [ -L "$entry" ] || continue
    [ "$entry" = "/run/cedana" ] && continue
    rm -rf "$entry"
done
rm -rf /dev/shm/*cedana*

# Remove all binaries and libraries from the host's filesystem
rm -f /usr/local/lib/*cedana*
rm -f /usr/local/bin/*cedana*
