#!/usr/bin/env bash

###############################
### Cedana Cloud Enrollment ###
###############################
#
# Tests enroll a throwaway cluster with Cedana Cloud and remove it when done. They sign in as the
# CI's machine user, which may make enrollment tokens for its organization:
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

# Enrolls a cluster of no spoke, for a daemon that talks to Cedana Cloud itself, and exports
# CEDANA_CONNECTION_URL and CEDANA_CONNECTION_AUTH_TOKEN for it.
# @param $1: The cluster's id
cloud_enroll() {
    local id="$1" enrollment credential
    enrollment=$(cloud_enrollment_token) || return 1
    credential=$(curl -sf --max-time 30 -X POST "$CEDANA_CLOUD_URL/v1/clusters:enroll" \
        -H "Content-Type: application/json" \
        -d "$(jq -nc --arg t "$enrollment" --arg id "$id" \
            '{enrollmentToken: $t, clusterId: $id, name: $id, kind: "standalone"}')" | jq -er .token) || {
        error_log "Could not enroll cluster $id with Cedana Cloud"
        return 1
    }
    export CEDANA_CONNECTION_URL="$CEDANA_CLOUD_URL" CEDANA_CONNECTION_AUTH_TOKEN="$credential"
}

# Removes the enrollment of every cluster of this name or id
# @param $1: The cluster's name or id
cloud_unenroll() {
    local name="$1" id
    for id in $(cloud_api GET /v1/clusters | jq -r --arg n "$name" '.clusters[]? | select(.name == $n or .id == $n) | .id'); do
        cloud_api DELETE "/v1/clusters/$id" >/dev/null || error_log "Could not remove cluster $id from Cedana Cloud"
    done
}
