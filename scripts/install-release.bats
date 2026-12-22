#!/usr/bin/env bats

# install-release.sh keeps no token where a user of the machine can read it. curl, systemctl and
# fuser are stubbed, and of cedana only the writing of its config is real. It installs into the
# system it runs on, so it runs only as root in a container, after `make cedana`:
#
#   docker run --rm -v "$PWD:/src" -w /src cedana/cedana-test:latest bats scripts/install-release.bats

bats_require_minimum_version 1.5.0

SCRIPT="$BATS_TEST_DIRNAME/install-release.sh"
CONFIG=/etc/cedana/config.json

setup() {
    if [ ! -f /.dockerenv ] || [ "$(id -u)" != 0 ] || [ ! -x "$BATS_TEST_DIRNAME/../cedana" ]; then
        skip "needs root in a container, and a built cedana"
    fi
    TMP="$(mktemp -d)"
    mkdir -p "$TMP/bin" /etc/cedana /etc/systemd/system
    export CURLS="$TMP/curls"

    cat >"$TMP/cedana" <<EOF2
#!/bin/bash
[[ " \$* " != *" --merge-config "* ]] || exec "$(realpath "$BATS_TEST_DIRNAME/../cedana")" "\$@"
EOF2
    cat >"$TMP/bin/curl" <<EOF2
#!/bin/bash
echo "\$*" >>"$CURLS"
out="\${*: -1}"
case "\$*" in
*spoke.sock*) echo '{"token": "cedana-session:SECRET"}' ;;
*cedana-ui.tar.gz*) tar -czf "\$out" -T /dev/null ;;
*) cp "$TMP/cedana" "\$out" ;;
esac
[[ "\$*" != *http_code* ]] || printf 200
EOF2
    # The spoke makes its CA, and the node agent its door.env
    cat >"$TMP/bin/systemctl" <<'EOF2'
#!/bin/bash
case "$*" in
"restart cedana-spoke.service") mkdir -p /var/lib/cedana-spoke && echo ca >/var/lib/cedana-spoke/ca.crt ;;
"restart cedana-machine-agent.service") (umask 077 && echo CEDANA_CONNECTION_URL=http://door >/etc/cedana/door.env) ;;
esac
EOF2
    printf '#!/bin/bash\n' | tee "$TMP/bin/fuser" "$TMP/bin/sleep" >/dev/null
    chmod +x "$TMP/cedana" "$TMP"/bin/*
    # An earlier install's config, with the connection in it and a setting of the user's
    echo '{"connection": {"url": "https://old", "auth_token": "OLD-SECRET"}, "log_level": "debug"}' >"$CONFIG"
    chmod 0644 "$CONFIG"
}

teardown() {
    rm -rf "${TMP:-}" /etc/cedana /var/lib/cedana-spoke
}

@test "a single machine keeps root's session out of config.json, and clears an earlier one" {
    run env PATH="$TMP/bin:$PATH" CEDANA_ENROLLMENT_TOKEN=cet_SECRET bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    [ "$(jq -c .connection "$CONFIG")" = '{"auth_token":"","url":""}' ]
    [ "$(jq -r .log_level "$CONFIG")" = debug ]
    run ! grep -r --exclude=enrollment-token SECRET /etc/cedana /etc/systemd/system /etc/profile.d
    [ "$(stat -c %a /etc/cedana/enrollment-token)" = 600 ]
    run ! grep SECRET "$CURLS" # every user can read a command line
}

@test "a given connection goes in door.env, for root alone, and is taken from there again" {
    run env PATH="$TMP/bin:$PATH" CEDANA_CONNECTION_URL=https://door CEDANA_CONNECTION_AUTH_TOKEN=SECRET bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    [ "$(jq -c .connection "$CONFIG")" = '{"auth_token":"","url":""}' ]
    [ "$(stat -c %a /etc/cedana/door.env)" = 600 ]
    grep -qx CEDANA_CONNECTION_AUTH_TOKEN=SECRET /etc/cedana/door.env
    run env -u CEDANA_CONNECTION_URL -u CEDANA_CONNECTION_AUTH_TOKEN PATH="$TMP/bin:$PATH" bash "$SCRIPT"
    [ "$status" -eq 0 ]
    grep -qx CEDANA_CONNECTION_URL=https://door /etc/cedana/door.env
}

@test "what Cedana Cloud refuses ends the install with its reason" {
    cat >"$TMP/bin/curl" <<'EOF2'
#!/bin/bash
echo '{"code":7, "message":"the agreement has ended", "details":[]}' >"${*: -1}"
printf 403
EOF2
    run env PATH="$TMP/bin:$PATH" CEDANA_ENROLLMENT_TOKEN=cet_SECRET bash "$SCRIPT"
    [ "$status" -ne 0 ]
    [[ "$output" == *"Error: the agreement has ended (403)"* ]]
}
