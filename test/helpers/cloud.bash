#!/usr/bin/env bash

###############################
### Cedana Cloud Enrollment ###
###############################
#
# Tests enroll a throwaway cluster with Cedana Cloud and deregister it when done, as an uninstall
# does: Cedana Cloud then lists it as removed, its usage kept. They sign in as the CI's machine
# user, which may make enrollment tokens for its organization:
#   CEDANA_CLOUD_URL                                     - Cedana Cloud
#   CEDANA_CLOUD_TOKEN_URL                               - the sign-in's OAuth token endpoint
#   CEDANA_CLOUD_CLIENT_ID, CEDANA_CLOUD_CLIENT_SECRET   - the machine user

# Prints a token of the machine user
cloud_sign_in() {
    curl -sf --max-time 30 -X POST "$CEDANA_CLOUD_TOKEN_URL" \
        -u "$CEDANA_CLOUD_CLIENT_ID:$CEDANA_CLOUD_CLIENT_SECRET" \
        -d grant_type=client_credentials \
        --data-urlencode "scope=openid urn:zitadel:iam:user:resourceowner" | jq -er .access_token
}

# Calls Cedana Cloud as the machine user. Prints the response, and fails unless the call succeeded.
# @param $1: Method
# @param $2: Path (e.g. "/v1/enrollment-tokens")
# @param $3: JSON payload (optional)
cloud_api() {
    local token
    token=$(cloud_sign_in) || {
        error_log "Could not sign in to Cedana Cloud as $CEDANA_CLOUD_CLIENT_ID"
        return 1
    }
    curl -sf --max-time 30 -X "$1" "$CEDANA_CLOUD_URL$2" \
        -H "Authorization: Bearer $token" \
        -H "Content-Type: application/json" \
        ${3:+-d "$3"}
}

# Prints a new single-use enrollment token
cloud_enrollment_token() {
    cloud_api POST /v1/enrollment-tokens '{}' | jq -er .token
}

# Enrolls a machine with no spoke, and serves its door from Cedana Cloud itself, where the daemon and
# plugin installs look for the helper's. Exports CEDANA_CLOUD_ENROLLMENT_TOKEN to deregister it with.
# @param $1: The cluster's id
cloud_enroll() {
    local id="$1" enrollment credential
    enrollment=$(cloud_enrollment_token) || return 1
    export CEDANA_CLOUD_ENROLLMENT_TOKEN="$enrollment"
    credential=$(curl -sf --max-time 30 -X POST "$CEDANA_CLOUD_URL/v1/clusters:enroll" \
        -H "Content-Type: application/json" \
        -d "$(jq -nc --arg t "$enrollment" --arg id "$id" \
            '{enrollmentToken: $t, clusterId: $id, name: $id, kind: "machine"}')" | jq -er .token) || {
        error_log "Could not enroll cluster $id with Cedana Cloud"
        return 1
    }
    mkdir -p /run/cedana
    # Not bats' file descriptors: it would wait for them to close
    CLOUD_CREDENTIAL="$credential" nohup python3 "$(dirname "${BASH_SOURCE[0]}")/door.py" \
        /run/cedana/door.sock "$CEDANA_CLOUD_URL" </dev/null >/tmp/cedana-door.log 2>&1 3>&- 4>&- &
    disown
    for _ in $(seq 50); do
        [ -S /run/cedana/door.sock ] && return 0
        sleep 0.1
    done
    error_log "The test door did not open: $(cat /tmp/cedana-door.log)"
    return 1
}

# Deregisters a cluster cloud_enroll enrolled, as uninstalling Cedana from it would
# @param $1: The cluster's id
cloud_deregister() {
    pkill -f 'helpers/door.py /run/cedana/door.sock' || true
    curl -sf --max-time 30 -X POST "$CEDANA_CLOUD_URL/v1/clusters:deregister" \
        -H "Content-Type: application/json" \
        -d "$(jq -nc --arg t "$CEDANA_CLOUD_ENROLLMENT_TOKEN" --arg id "$1" '{enrollmentToken: $t, clusterId: $id}')" >/dev/null ||
        error_log "Could not deregister cluster $1 from Cedana Cloud"
}

# Removes the clusters that cancelled runs left (their teardown never ran): clusters named as CI
# names them (ci-regression-<ns>, test-<provider>-<ns>) and unseen for longer than a job runs.
# Without this each shows as offline in the hosted UI for a week, until it is inactive.
cloud_forget_stale() {
    local id
    for id in $(cloud_api GET /v1/clusters | jq -r --argjson before "$(($(date +%s) - 6 * 3600))" '
        .clusters[]? | select(.name | test("^(ci-regression|test-[a-z0-9]+)-[0-9]{19}$"))
        | select(((.lastSeen // .enrolledAt) | sub("\\.[0-9]+"; "") | fromdateiso8601) < $before) | .id'); do
        cloud_api DELETE "/v1/clusters/$id" >/dev/null || error_log "Could not remove stale cluster $id from Cedana Cloud"
    done
}

# Removes every enrolled cluster of this name or id, as a person would one that is gone
# @param $1: The cluster's name or id
cloud_unenroll() {
    local name="$1" id
    for id in $(cloud_api GET /v1/clusters | jq -r --arg n "$name" '.clusters[]? | select(.name == $n or .id == $n) | .id'); do
        cloud_api DELETE "/v1/clusters/$id" >/dev/null || error_log "Could not remove cluster $id from Cedana Cloud"
    done
}
