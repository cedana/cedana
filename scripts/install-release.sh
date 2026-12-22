#!/bin/bash
set -euo pipefail

# This is a one-shot script to install the current release version of Cedana.
#
# With CEDANA_ENROLLMENT_TOKEN, from Cedana's UI, the machine becomes a cluster of one node: it runs
# its own spoke, which enrolls it with Cedana Cloud and serves its UI on loopback, and Cedana and
# its plugins install through that spoke. Otherwise Cedana installs through the connection
# (CEDANA_CONNECTION_URL and CEDANA_CONNECTION_AUTH_TOKEN) to an existing spoke's door.

export APP_NAME="cedana"

# VERSION will be automatically injected by the CI workflow
VERSION=${VERSION:-"latest"}
export APP_PATH="/usr/local/bin/$APP_NAME"
export CEDANA_PLUGINS_LIB_DIR=${CEDANA_PLUGINS_LIB_DIR:-"/usr/local/lib/"}
export CEDANA_PLUGINS_BIN_DIR=${CEDANA_PLUGINS_BIN_DIR:-"/usr/local/bin/"}
export PATH="$CEDANA_PLUGINS_BIN_DIR:$PATH"

# If VERSION doesn't start with 'v' (not a semver tag), set CEDANA_PLUGINS_BUILDS to "alpha"
if [[ ! "$VERSION" =~ ^v ]]; then
    export CEDANA_PLUGINS_BUILDS=${CEDANA_PLUGINS_BUILDS:-"alpha"}
else
    export CEDANA_PLUGINS_BUILDS=${CEDANA_PLUGINS_BUILDS:-"release"}
fi

ARCH=$(uname -m)
if [[ "$ARCH" == "x86_64" ]]; then
    ARCH="amd64"
elif [[ "$ARCH" == "aarch64" ]]; then
    ARCH="arm64"
else
    echo "Error: Unsupported architecture: $ARCH" >&2
    exit 1
fi

# download <token command> <url> <file> [curl option...]: fetches the URL with the token the command
# prints, or fails with the reason the answer gives, such as what the organization's agreement does not
# include. It waits while the spoke is enrolling the cluster.
download() {
    local token=$1 url=$2 file=$3 code=""
    shift 3
    for _ in $(seq 24); do
        # The token goes in by a file descriptor: every user can read a command line. It is made
        # anew for each try, as MUNGE's works once.
        code=$(curl -sSL -w '%{http_code}' -H @<(printf 'Authorization: Bearer %s' "$($token)") "$@" "$url" -o "$file") || true
        [[ "$code" != 200 ]] || return 0
        grep -q 'being enrolled' "$file" 2>/dev/null || break
        echo "Waiting for the spoke to enroll the cluster..." >&2
        sleep 5
    done
    echo "Error: $(grep -oP '"message"\s*:\s*"\K[^"]+' "$file" 2>/dev/null || head -c 500 "$file" 2>/dev/null || true) ($code)" >&2
    rm -f "$file"
    return 1
}

##################################
# A single machine: its own spoke #
##################################

MACHINE=0
CURL_CA=()
if [[ -n "${CEDANA_ENROLLMENT_TOKEN:-}" || -s /etc/cedana/enrollment-token ]]; then
    MACHINE=1
    CEDANA_CLOUD_URL=${CEDANA_CLOUD_URL:-"https://cloud.cedana.ai"}
    CEDANA_PROPAGATOR_VERSION=${CEDANA_PROPAGATOR_VERSION:-"latest"}
    CEDANA_UI_VERSION=${CEDANA_UI_VERSION:-"latest"}
    # The spoke keeps the logs and steps of every checkpoint and restore, for its UI
    export CEDANA_METRICS_ENABLED=${CEDANA_METRICS_ENABLED:-true}
    mkdir -p /etc/cedana
    if [[ -n "${CEDANA_ENROLLMENT_TOKEN:-}" ]]; then
        (umask 077 && printf '%s' "$CEDANA_ENROLLMENT_TOKEN" >/etc/cedana/enrollment-token)
    fi
    # The spoke and its UI come from Cedana Cloud for the enrollment token, which the spoke then
    # enrolls the machine with. Only root reads the token.
    fetch_cloud() {
        download "cat /etc/cedana/enrollment-token" \
            "${CEDANA_CLOUD_URL}/v1/registry/binaries/$1/file?version=$2&arch=${ARCH}&build=${CEDANA_PLUGINS_BUILDS}" "$3"
    }
    mkdir -p /usr/local/sbin
    fetch_cloud cedana-spoke "$CEDANA_PROPAGATOR_VERSION" /usr/local/sbin/cedana-spoke.tmp
    chmod 0755 /usr/local/sbin/cedana-spoke.tmp
    mv -f /usr/local/sbin/cedana-spoke.tmp /usr/local/sbin/cedana-spoke
    # The UI, which the spoke serves on loopback: reach it with ssh -L 3000:localhost:3000 <this
    # machine>, then http://localhost:3000, and sign in with `cedana machine session`.
    rm -rf /usr/local/share/cedana-ui.new
    mkdir -p /usr/local/share/cedana-ui.new
    fetch_cloud cedana-ui.tar.gz "$CEDANA_UI_VERSION" /usr/local/share/cedana-ui.tar.gz.tmp
    tar -xzf /usr/local/share/cedana-ui.tar.gz.tmp -C /usr/local/share/cedana-ui.new
    rm -rf /usr/local/share/cedana-ui /usr/local/share/cedana-ui.tar.gz.tmp
    mv /usr/local/share/cedana-ui.new /usr/local/share/cedana-ui
    cat <<UNIT >/etc/systemd/system/cedana-spoke.service
[Unit]
Description=Cedana spoke
Wants=network-online.target
After=network-online.target

[Service]
ExecStart=/usr/local/sbin/cedana-spoke --platform=machine --cloud=${CEDANA_CLOUD_URL} --enrollment-token-file=/etc/cedana/enrollment-token --remote-control=${CEDANA_REMOTE_CONTROL:-true} --storage=${CEDANA_STORAGE:-} --ui-dir=/usr/local/share/cedana-ui
User=root
Restart=always
RestartSec=5
StandardOutput=append:/var/log/cedana-spoke.log
StandardError=append:/var/log/cedana-spoke.log

[Install]
WantedBy=multi-user.target
UNIT
    systemctl daemon-reload
    systemctl enable --quiet cedana-spoke.service
    systemctl restart cedana-spoke.service

    # Cedana comes through the spoke's door, as root, who signs in on the spoke's socket.
    session=""
    for _ in $(seq 60); do
        if [[ -s /var/lib/cedana-spoke/ca.crt ]] &&
            session=$(curl -fsS --unix-socket /run/cedana/spoke.sock -X POST http://spoke/session |
                python3 -c 'import json,sys; print(json.load(sys.stdin)["token"], end="")'); then
            break
        fi
        echo "Waiting for the spoke..."
        sleep 2
    done
    [[ -n "$session" ]] || {
        echo "Error: the spoke doesn't answer; see /var/log/cedana-spoke.log" >&2
        exit 1
    }
    export CEDANA_CONNECTION_URL="https://localhost:8443" CEDANA_CONNECTION_AUTH_TOKEN="$session"
    CURL_CA=(--cacert /var/lib/cedana-spoke/ca.crt)
fi

###############################
# Download and install Cedana #
###############################

# If they're not set in the environment, try to load values from an earlier install's door.env, or
# from /etc/cedana/config.json
if [[ "$MACHINE" == "1" ]]; then
    : # the spoke's door, above
elif [[ -z "${CEDANA_CONNECTION_URL:-}" && -s /etc/cedana/door.env ]]; then
    # shellcheck disable=SC1091
    . /etc/cedana/door.env
elif [[ -f "/etc/cedana/config.json" ]]; then
    if command -v jq &>/dev/null; then
        # Use jq if available
        [[ -z "${CEDANA_CONNECTION_URL:-}" ]] && CEDANA_CONNECTION_URL=$(jq -r '.connection.url // empty' /etc/cedana/config.json 2>/dev/null || true)
        [[ -z "${CEDANA_CONNECTION_AUTH_TOKEN:-}" ]] && CEDANA_CONNECTION_AUTH_TOKEN=$(jq -r '.connection.auth_token // empty' /etc/cedana/config.json 2>/dev/null || true)
    else
        # Fallback to grep/sed if jq is not available
        [[ -z "${CEDANA_CONNECTION_URL:-}" ]] && CEDANA_CONNECTION_URL=$(grep -oP '"url"\s*:\s*"\K[^"]+' /etc/cedana/config.json 2>/dev/null || true)
        [[ -z "${CEDANA_CONNECTION_AUTH_TOKEN:-}" ]] && CEDANA_CONNECTION_AUTH_TOKEN=$(grep -oP '"auth_token"\s*:\s*"\K[^"]+' /etc/cedana/config.json 2>/dev/null || true)
    fi
else
    # avoid unbound var errors
    export CEDANA_CONNECTION_URL="${CEDANA_CONNECTION_URL:-}"
    export CEDANA_CONNECTION_AUTH_TOKEN="${CEDANA_CONNECTION_AUTH_TOKEN:-}"
fi

if [[ -z "${CEDANA_CONNECTION_URL:-}" ]]; then
    echo "Error: CEDANA_CONNECTION_URL environment variable is not set" >&2
    exit 1
fi
if [[ -z "${CEDANA_CONNECTION_AUTH_TOKEN:-}" ]]; then
    echo "Error: CEDANA_CONNECTION_AUTH_TOKEN environment variable is not set" >&2
    exit 1
fi

fuser -k -TERM "$APP_PATH" || true
sleep 5

connection_token() { printf '%s' "$CEDANA_CONNECTION_AUTH_TOKEN"; }
download connection_token \
    "${CEDANA_CONNECTION_URL}/v1/registry/binaries/cedana/file?version=${VERSION}&arch=${ARCH}&build=${CEDANA_PLUGINS_BUILDS}" \
    "$APP_PATH.tmp" "${CURL_CA[@]}"
if [[ "$MACHINE" == "1" && "${CEDANA_STORAGE:-}" == cedana://* ]]; then
    # Said now, not at the first checkpoint. It asks where a file would go, and writes none.
    answer=$(mktemp)
    download connection_token "${CEDANA_CONNECTION_URL}/v1/storage/files:upload" "$answer" "${CURL_CA[@]}" \
        -H "Content-Type: application/json" -d '{"path": "install-check"}' ||
        echo "Warning: checkpoints will fail. Install with CEDANA_STORAGE set to other storage, or add storage to the agreement." >&2
    rm -f "$answer"
fi
mv -f "$APP_PATH.tmp" "$APP_PATH"
chmod +x "$APP_PATH"

# Delete any existing Cedana plugin libs to avoid incompatibilities with the new version
rm -rf "${CEDANA_PLUGINS_LIB_DIR}"/libcedana-*.so

# Update /etc/profile.d/cedana.sh with the new environment variables for plugins
PROFILE_D_FILE="/etc/profile.d/cedana.sh"
if ! {
    echo "#!/bin/sh"
    echo "export PATH=${CEDANA_PLUGINS_BIN_DIR}:\$PATH"
    } > "$PROFILE_D_FILE" 2>/dev/null || ! chmod +x "$PROFILE_D_FILE" 2>/dev/null; then
    echo "Warning: Failed to update $PROFILE_D_FILE. Plugin environment variables may need to be set manually." >&2
    echo "Please add the following lines to your shell profile:" >&2
    echo "export PATH=${CEDANA_PLUGINS_BIN_DIR}:\$PATH" >&2
fi

# Not the connection, whose token is root's: every user can read config.json. An earlier install's
# is cleared from it. Root alone reads door.env, which the daemon's service and plugin installs take
# the connection from; on a single machine the helper writes it, below.
if [[ "$MACHINE" != "1" ]]; then
    mkdir -p /etc/cedana
    (umask 077 && printf 'CEDANA_CONNECTION_URL=%s\nCEDANA_CONNECTION_AUTH_TOKEN=%s\n' \
        "$CEDANA_CONNECTION_URL" "$CEDANA_CONNECTION_AUTH_TOKEN" >/etc/cedana/door.env.tmp)
    mv -f /etc/cedana/door.env.tmp /etc/cedana/door.env
fi
version=$(env -u CEDANA_CONNECTION_URL -u CEDANA_CONNECTION_AUTH_TOKEN \
    "$APP_PATH" --config '{"connection":{"url":"","auth_token":""}}' --merge-config version)
echo "Installed Cedana version $version"

if [[ "$MACHINE" == "1" ]]; then
    # The helper first: what follows reaches the spoke through its door, with its token.
    cat <<UNIT >/etc/systemd/system/cedana-machine-helper.service
[Unit]
Description=Cedana helper
After=cedana-spoke.service

[Service]
ExecStart=$APP_PATH machine helper
User=root
Restart=always
RestartSec=5
StandardOutput=append:/var/log/cedana-machine-helper.log
StandardError=append:/var/log/cedana-machine-helper.log

[Install]
WantedBy=multi-user.target
UNIT
    systemctl daemon-reload
    systemctl enable --quiet cedana-machine-helper.service
    systemctl restart cedana-machine-helper.service
    for _ in $(seq 30); do
        [[ -s /etc/cedana/door.env ]] && break
        sleep 1
    done
    set -a
    # shellcheck disable=SC1091
    . /etc/cedana/door.env
    set +a
    # shellcheck disable=SC2086
    $APP_PATH plugin install ${CEDANA_PLUGINS:-criu}
    $APP_PATH machine setup
    # It says hello again, now with the daemon's components.
    systemctl restart cedana-machine-helper.service
    echo "This machine is a Cedana cluster of one node. Its UI: ssh -L 3000:localhost:3000 <this machine>, then http://localhost:3000; sign in with the token of: cedana machine session"
fi
