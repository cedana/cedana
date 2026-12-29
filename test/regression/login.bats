#!/usr/bin/env bats

# bats file_tags=base,login

# A machine with only the cedana command, in no cluster: it logs in to Cedana Cloud, which then gives it plugins.

load ../helpers/utils
load ../helpers/cloud

load_lib support
load_lib assert

setup() {
    # In no cluster: without the door that the suite opened, and with a config and plugins of its own
    export CEDANA_DOOR="$BATS_TEST_TMPDIR/door.sock" CEDANA_CONFIG_DIR="$BATS_TEST_TMPDIR/config"
    export CEDANA_PLUGINS_BIN_DIR="$BATS_TEST_TMPDIR/bin" CEDANA_PLUGINS_LIB_DIR="$BATS_TEST_TMPDIR/lib"
    export CEDANA_PLUGINS_BUILDS=alpha
    cd "$BATS_TEST_TMPDIR" || return 1 # not beside the builds under test, which it would install
    mkdir -p "$CEDANA_CONFIG_DIR" "$CEDANA_PLUGINS_BIN_DIR" "$CEDANA_PLUGINS_LIB_DIR"
}

teardown() {
    cedana logout || true
}

# Starts a login and answers it as a person would in the UI: login_answered <true|false>
login_answered() {
    local out="$BATS_TEST_TMPDIR/login" code="" pid
    cedana login ci.cedana.ai >"$out" 2>&1 3>&- 4>&- &
    pid=$!
    for _ in $(seq 60); do
        code="$(grep -oP '/approve\?code=\K[A-Z]{4}-[A-Z]{4}$' "$out")" && break
        sleep 0.5
    done
    cloud_api POST "/v1/logins/$code:answer" "{\"approve\": $1}" >/dev/null || return 1
    wait "$pid"
    local status=$?
    cat "$out"
    return "$status"
}

@test "login: with a code that someone approves, then plugins, then logout" {
    run cedana plugin install criu@criu-dev
    assert_failure
    assert_output --partial "sudo cedana login"

    run login_answered true
    assert_success
    assert_output --partial "Logged in to"
    [ "$(stat -c %a "$CEDANA_CONFIG_DIR/login.json")" = 600 ]

    cedana plugin install criu@criu-dev
    [ -x "$CEDANA_PLUGINS_BIN_DIR/criu" ]

    run cedana logout
    assert_success
    run cedana logout
    assert_failure
    assert_output --partial "not logged in"
}

@test "login: refused" {
    run login_answered false
    assert_failure
    assert_output --partial "refused"
    run cedana logout
    assert_output --partial "not logged in"
}

@test "login: with a machine's access key, and not with one for the API" {
    local key name
    name=ci-login-$(unix_nano) # no two of an organization's have the same
    key="$(cloud_api POST /v1/access-keys "{\"name\": \"$name\", \"kind\": \"organization\", \"days\": 1}")"
    run cedana login --with-key <<<"$(jq -r .secret <<<"$key")"
    cloud_api DELETE "/v1/access-keys/$(jq -r .id <<<"$key")" >/dev/null
    assert_failure
    assert_output --partial "this access key is for the API"

    cedana login --with-key <<<"$(cloud_api POST /v1/access-keys '{"name": "ci-login", "kind": "machine"}' | jq -r .secret)"
    cedana logout
}
