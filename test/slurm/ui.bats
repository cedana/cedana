#!/usr/bin/env bats

# bats file_tags=slurm,ui

# The UI the spoke serves on its node, as an SSH tunnel reaches it: a MUNGE credential, which
# works once, signs in for a session the UI keeps.

load ../helpers/utils
load ../helpers/slurm

# Runs curl on the spoke's node against its UI. Prints the body, then the HTTP code on its own line.
ui_curl() {
    docker exec "$(slurm_spoke_container)" curl -sS -w "\n%{http_code}" "$@"
}

# bats test_tags=ui
@test "The spoke serves the UI, signed in with a MUNGE credential" {
    local url="http://127.0.0.1:$SLURM_SPOKE_UI_PORT" out credential token node

    out="$(ui_curl "$url/")"
    [[ "$out" == *'<div id="root">'* ]]
    out="$(ui_curl "$url/config.js")"
    [[ "$out" == *'"AUTH_MODE":"slurm"'* ]]

    # The API needs a sign-in
    out="$(ui_curl "$url/v1/clusters/local/nodes")"
    [ "${out##*$'\n'}" = "401" ]

    # A credential signs in once
    credential="$(docker exec "$(slurm_spoke_container)" munge -s cedana-spoke)"
    out="$(ui_curl -X POST -H "Authorization: Bearer $credential" "$url/slurm/session")"
    [ "${out##*$'\n'}" = "200" ]
    token="$(jq -r .token <<<"${out%$'\n'*}")"
    [[ "$token" == cedana-session:* ]]
    out="$(ui_curl -X POST -H "Authorization: Bearer $credential" "$url/slurm/session")"
    [ "${out##*$'\n'}" = "401" ]

    # The session is kept, and calls the API as the credential's user
    node="$(docker exec "$(slurm_spoke_container)" hostname -s)"
    out="$(ui_curl -H "Authorization: Bearer $token" "$url/v1/clusters/local/nodes")"
    [ "${out##*$'\n'}" = "200" ]
    [[ "$out" == *"\"$node\""* ]]
}
