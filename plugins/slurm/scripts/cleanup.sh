#!/bin/bash
set -euo pipefail

# Runs before the cedana service is reset and before uninstall.sh, so that when
# cedana-slurm cleanup fails or refuses, destroy stops with the service, binaries
# and config still in place, and can be retried.
if [ -x "${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm" ]; then
    "${CEDANA_PLUGINS_BIN_DIR}/cedana-slurm" cleanup
fi
