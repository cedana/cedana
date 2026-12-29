#!/usr/bin/env bats

# install-release.sh keeps no token where a user of the machine can read it. curl and
# systemctl are stubbed, and of cedana only the writing of its config is real. It installs into the
# system it runs on, so it runs only as root in a container, with a built cedana:
#
#   make test-scripts

bats_require_minimum_version 1.5.0

SCRIPT="$BATS_TEST_DIRNAME/install-release.sh"
CONFIG=/etc/cedana/config.json

setup() {
    if [ ! -f /.dockerenv ] || [ "$(id -u)" != 0 ] || [ ! -x "$BATS_TEST_DIRNAME/../cedana" ]; then
        skip "needs root in a container, and a built cedana"
    fi
    TMP="$(mktemp -d)"
    mkdir -p "$TMP/bin" /etc/cedana /etc/systemd/system /run/cedana
    export CURLS="$TMP/curls"

    cat >"$TMP/cedana" <<EOF2
#!/bin/bash
[[ "\$*" != "plugin list" ]] || printf 'criu 8 MiB installed v1 v1 now\nrunc 1 MiB outdated v1 v2 now\ncrun 1 MiB available v2 now\n'
[[ "\$*" != "plugin install"* ]] || { echo "\$*" >"$TMP/installed"; [[ ! -e "$TMP/no-registry" ]]; } || exit 1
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
    # The spoke makes its CA, and the helper its door
    cat >"$TMP/bin/systemctl" <<'EOF2'
#!/bin/bash
case "$*" in
"restart cedana-spoke.service") mkdir -p /var/lib/cedana-spoke && echo ca >/var/lib/cedana-spoke/ca.crt ;;
"restart cedana-machine-helper.service") rm -f /run/cedana/door.sock; python3 -c 'import socket; socket.socket(socket.AF_UNIX).bind("/run/cedana/door.sock")' ;;
esac
EOF2
    printf '#!/bin/bash\n' >"$TMP/bin/sleep"
    chmod +x "$TMP/cedana" "$TMP"/bin/*
    echo '{"log_level": "debug"}' >"$CONFIG" # an earlier install's, with a setting of the user's
    chmod 0644 "$CONFIG"
}

teardown() {
    rm -rf "${TMP:-}" /etc/cedana /var/lib/cedana-spoke /run/cedana/door.sock /etc/systemd/system/cedana-spoke.service /usr/local/bin/cedana
}

@test "an install keeps its secrets out of what users can read, and the user's settings" {
    run env PATH="$TMP/bin:$PATH" CEDANA_ENROLLMENT_TOKEN=cet_SECRET bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    [ "$(jq -r .log_level "$CONFIG")" = debug ]
    run ! grep -r --exclude=enrollment-token SECRET /etc/cedana /etc/systemd/system /etc/profile.d
    [ "$(stat -c %a /etc/cedana/enrollment-token)" = 600 ]
    run ! grep SECRET "$CURLS" # every user can read a command line
}

@test "a second install needs no token, and a first one says it does" {
    run env -u CEDANA_ENROLLMENT_TOKEN PATH="$TMP/bin:$PATH" bash "$SCRIPT"
    [ "$status" -ne 0 ]
    [[ "$output" == *"set CEDANA_ENROLLMENT_TOKEN"* ]]
    (umask 077 && printf cet_SECRET >/etc/cedana/enrollment-token)
    run env -u CEDANA_ENROLLMENT_TOKEN PATH="$TMP/bin:$PATH" CEDANA_CHECKPOINT_DIR=cedana://box CEDANA_REMOTE_CONTROL=false \
        CEDANA_PLUGINS="criu criu/cuda@v1 runc gpu" CEDANA_PLUGINS_CRIU_VERSION=v4.3 CEDANA_PLUGINS_GPU_VERSION=feat/x bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    [ "$(cat "$TMP/installed")" = "plugin install --exact criu@v4.3 criu/cuda@v1 runc gpu@feat/x storage/cedana" ] # the release's

    # and keeps what the machine was installed with
    run env -u CEDANA_ENROLLMENT_TOKEN PATH="$TMP/bin:$PATH" bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    grep -q -- '--remote-control=false --checkpoint-dir=cedana://box ' /etc/systemd/system/cedana-spoke.service
    [ "$(cat "$TMP/installed")" = "plugin install --exact criu runc storage/cedana" ]
}

@test "an upgrade cut short is finished by the next run, with the plugins that were here" {
    touch "$TMP/no-registry"
    run env PATH="$TMP/bin:$PATH" CEDANA_ENROLLMENT_TOKEN=cet_SECRET CEDANA_PLUGINS="criu containerd gpu" bash "$SCRIPT"
    [ "$status" -ne 0 ]
    rm "$TMP/no-registry"
    for want in "criu containerd gpu" "criu runc"; do # then what is installed again
        run env -u CEDANA_ENROLLMENT_TOKEN PATH="$TMP/bin:$PATH" bash "$SCRIPT"
        echo "$output"
        [ "$status" -eq 0 ]
        [ "$(cat "$TMP/installed")" = "plugin install --exact $want" ]
    done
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
