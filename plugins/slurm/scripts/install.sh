#!/bin/bash
set -euo pipefail

# NOTE: This is called from a Cedana binary so assuming it's already installed

# Merge new config defaults without overwriting existing user config values. Users run nothing through the
# node's daemon, outside of what SLURM gave them.
CEDANA_ALLOW_USERS=false "$APP_PATH" --merge-config version
