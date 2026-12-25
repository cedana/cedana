#!/bin/bash
set -euo pipefail

# Installs Cedana on a single machine, which becomes a cluster of one node:
#
#   curl -fsSL https://cloud.cedana.ai/install/machine | sudo CEDANA_ENROLLMENT_TOKEN=<token> bash
#
# The token is from Cedana's UI. The machine runs its own spoke, which enrolls it with Cedana Cloud and
# serves its UI on loopback, and Cedana and its plugins install through that spoke. Run again, it
# upgrades with the same settings and plugins, and needs no token. Kubernetes takes Cedana from its Helm chart, a SLURM cluster from
# /install/slurm, and /install/cedana installs the cedana command alone.
#
# Cedana Cloud serves this script with what it installs put in as exports after the first line: its own
# address and the release's versions.

{ # read whole before any of it runs, so a download cut short runs nothing

cd / # cedana plugin install takes a plugin's files from where it runs, if they are there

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
# include. It tries again after a transfer that breaks off, and while the spoke enrolls the cluster.
download() {
    local token=$1 url=$2 file=$3 code="" broken=0
    shift 3
    for _ in $(seq 24); do
        # The token goes in by a file descriptor: every user can read a command line. It is made
        # anew for each try, as the spoke's may work once.
        if code=$(curl -sSL -w '%{http_code}' -H @<(printf 'Authorization: Bearer %s' "$($token)") "$@" "$url" -o "$file"); then
            [[ "$code" != 200 ]] || return 0
            grep -q 'being enrolled' "$file" 2>/dev/null || break
            echo "Waiting for the spoke to enroll the cluster..." >&2
        else
            broken=$((broken + 1))
            if ((broken == 3)); then
                echo "Error: $url could not be downloaded" >&2
                return 1
            fi
        fi
        sleep 5
    done
    echo "Error: $(grep -oP '"message"\s*:\s*"\K[^"]+' "$file" 2>/dev/null || head -c 500 "$file" 2>/dev/null || true) ($code)" >&2
    rm -f "$file"
    return 1
}

#############
# Its spoke #
#############

if [[ -z "${CEDANA_ENROLLMENT_TOKEN:-}" && ! -s /etc/cedana/enrollment-token ]]; then
    echo "Error: set CEDANA_ENROLLMENT_TOKEN, an enrollment token from the Cedana UI ('Add a cluster')" >&2
    exit 1
fi
# kept <flag>: what the spoke installed here runs with, for an upgrade that doesn't say otherwise
kept() { { grep -oE -- " --$1=[^ ]*" /etc/systemd/system/cedana-spoke.service 2>/dev/null || true; } | cut -d= -f2-; }
CEDANA_CHECKPOINT_DIR=${CEDANA_CHECKPOINT_DIR:-$(kept checkpoint-dir)}
[[ -z "$CEDANA_CHECKPOINT_DIR" ]] || export CEDANA_CHECKPOINT_DIR # cedana's own setting too, checkpoint.dir
CEDANA_REMOTE_CONTROL=${CEDANA_REMOTE_CONTROL:-$(kept remote-control)}
# The plugins of an install that was cut short, whose files may be gone by now
PENDING=/etc/cedana/plugins.pending
CEDANA_PLUGINS=${CEDANA_PLUGINS:-$(cat "$PENDING" 2>/dev/null || true)}
if [[ -z "$CEDANA_PLUGINS" ]]; then
    CEDANA_PLUGINS=criu
    # An upgrade has the plugins that are here, of the new release
    [[ ! -x "$APP_PATH" ]] ||
        CEDANA_PLUGINS+=" $("$APP_PATH" plugin list 2>/dev/null | sed -nE '/^criu /d; s/^([a-z][^ ]*) .* (installed|outdated) .*/\1/p' | xargs)"
fi
if [[ "$CEDANA_CHECKPOINT_DIR" == *://* && " $CEDANA_PLUGINS " != *" storage/${CEDANA_CHECKPOINT_DIR%%://*} "* ]]; then
    CEDANA_PLUGINS+=" storage/${CEDANA_CHECKPOINT_DIR%%://*}"
fi
CEDANA_CLOUD_URL=${CEDANA_CLOUD_URL:-"https://cloud.cedana.ai"}
CEDANA_PROPAGATOR_VERSION=${CEDANA_PROPAGATOR_VERSION:-"latest"}
CEDANA_UI_VERSION=${CEDANA_UI_VERSION:-"latest"}
# The spoke keeps the logs and steps of every checkpoint and restore, for its UI. An upgrade leaves that as it is.
[[ -e /etc/systemd/system/cedana-spoke.service ]] || export CEDANA_METRICS=${CEDANA_METRICS:-true}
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
# What an upgrade means to the checkpoints that are here, which the spoke before keeps count of: said now
# and at the end
checkpoints_note=""
if [[ -n "${CEDANA_CHECKPOINT_FORMATS:-}" && -s /var/lib/cedana-spoke/checkpoints.json ]]; then
    checkpoints_note=$(timeout 20 /usr/local/sbin/cedana-spoke checkpoints --release="$VERSION" --formats="$CEDANA_CHECKPOINT_FORMATS" || true)
    [[ -z "$checkpoints_note" ]] || printf '%s\n\n' "$checkpoints_note"
fi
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
ExecStart=/usr/local/sbin/cedana-spoke --platform=machine --installed-release=${VERSION} --cloud=${CEDANA_CLOUD_URL} --enrollment-token-file=/etc/cedana/enrollment-token --remote-control=${CEDANA_REMOTE_CONTROL:-true} --checkpoint-dir=${CEDANA_CHECKPOINT_DIR} --ui-dir=/usr/local/share/cedana-ui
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
            grep -oP '"token"\s*:\s*"\K[^"]+'); then
        break
    fi
    echo "Waiting for the spoke..."
    sleep 2
done
[[ -n "$session" ]] || {
    echo "Error: the spoke doesn't answer; see /var/log/cedana-spoke.log" >&2
    exit 1
}

###############################
# Download and install Cedana #
###############################

session_token() { printf '%s' "$session"; }
# through_spoke <path> <file> [curl option...]: asks through the spoke's door, as root here
through_spoke() {
    download session_token "https://localhost:8443$1" "$2" --cacert /var/lib/cedana-spoke/ca.crt "${@:3}"
}
through_spoke "/v1/registry/binaries/cedana/file?version=${VERSION}&arch=${ARCH}&build=${CEDANA_PLUGINS_BUILDS}" "$APP_PATH.tmp"
if [[ "$CEDANA_CHECKPOINT_DIR" == cedana://* ]]; then
    # Said now, not at the first checkpoint. It asks where a file would go, and writes none.
    answer=$(mktemp)
    through_spoke /v1/storage/files:upload "$answer" \
        -H "Content-Type: application/json" -d '{"path": "install-check"}' ||
        echo "Warning: checkpoints will fail. Install with CEDANA_CHECKPOINT_DIR set to another place, or add storage to the agreement." >&2
    rm -f "$answer"
fi
echo "$CEDANA_PLUGINS" >"$PENDING"
chmod 0755 "$APP_PATH.tmp"
mv -f "$APP_PATH.tmp" "$APP_PATH"

# cedana crashes on a plugin built with another version of it. Not the GPU plugin, which running jobs
# use, and cedana doesn't load.
find "$CEDANA_PLUGINS_LIB_DIR" -maxdepth 1 -name 'libcedana-*.so' ! -name 'libcedana-gpu*' -delete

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

version=$("$APP_PATH" --merge-config version)
echo "Installed Cedana version $version"
# A login of the machine's own (cedana login), from before it was a cluster, is not needed any more
"$APP_PATH" logout &>/dev/null || true

# The helper first: what follows reaches the spoke through its door.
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
rm -f /run/cedana/door.sock # an earlier helper's
systemctl restart cedana-machine-helper.service
for _ in $(seq 30); do
    [[ -S /run/cedana/door.sock ]] && break
    sleep 1
done
# release_of <plugin>: the version of a plugin released on its own that goes with this release, as Cedana
# Cloud says, or nothing for the registry's latest. Cedana's own plugins are always of its release.
release_of() {
    case "$1" in
        *@*) ;; # says itself
        criu | criu/*) echo "${CEDANA_PLUGINS_CRIU_VERSION:-}" ;;
        gpu | gpu/*) echo "${CEDANA_PLUGINS_GPU_VERSION:-}" ;;
        streamer) echo "${CEDANA_PLUGINS_STREAMER_VERSION:-}" ;;
        oci-runtime) echo "${CEDANA_PLUGINS_OCI_RUNTIME_VERSION:-}" ;;
    esac
}
plugins=()
for plugin in $CEDANA_PLUGINS; do
    version=$(release_of "$plugin")
    plugins+=("$plugin${version:+@$version}")
done
# Exact: an older plugin does not stay in place of one that could not be fetched
$APP_PATH plugin install --exact "${plugins[@]}"
rm -f "$PENDING"
$APP_PATH machine setup
# It says hello again, now with the daemon's components.
systemctl restart cedana-machine-helper.service
echo "This machine is a Cedana cluster of one node. Its UI: ssh -L 3000:localhost:3000 <this machine>, then http://localhost:3000; sign in with the token of: cedana machine session"
[[ -z "$checkpoints_note" ]] || printf '\n%s\n' "$checkpoints_note"
}
