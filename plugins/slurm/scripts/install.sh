#!/bin/bash
set -euo pipefail

# NOTE: This is called from a Cedana binary so assuming it's already installed

# Merge new config defaults without overwriting existing user config values. Not the connection to
# the spoke's door: its token is root's alone (the node agent's door.env), and config.json is
# readable by every user. An earlier install's connection is cleared from it.
env -u CEDANA_CONNECTION_URL -u CEDANA_CONNECTION_AUTH_TOKEN \
    "$APP_PATH" --config '{"connection":{"url":"","auth_token":""}}' --merge-config version
