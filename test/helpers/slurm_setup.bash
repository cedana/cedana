#!/usr/bin/env bash
# shellcheck disable=SC2016

##############################
# SLURM Cluster Setup
##############################

source "$(dirname "${BASH_SOURCE[0]}")/slurm_spoke.bash"
source "$(dirname "${BASH_SOURCE[0]}")/cloud.bash"

CEDANA_SLURM_DIR="${CEDANA_SLURM_DIR:-}"

SLURM_DATA_DIR="${SLURM_DATA_DIR:-/data}"
SLURM_CONTROLLER_CONTAINER="${SLURM_CONTROLLER_CONTAINER:-slurm-controller}"
CEDANA_INSTALL_STAGE="${CEDANA_INSTALL_STAGE:-/tmp/cedana-slurm-install}"
# Must match docker-deploy.sh COMPUTE_NODES / LOGIN_NODES
COMPUTE_NODES="${COMPUTE_NODES:-1}"
LOGIN_NODES="${LOGIN_NODES:-1}"

# How Cedana gets on the cluster. The suites run the same on each, so an install is tested by all of them:
#   builds        this run's builds, copied into the /usr/local that the nodes share, and set up by hand
#   node-by-node  cedana-slurm's installer, on one node after another, each with a /usr/local of its own
#   all-nodes     the installer once, on the login node, for all of SLURM's nodes, which share /usr/local
#   configless    as all-nodes, where the nodes have a /usr/local of their own and SLURM's configuration
#                 comes from slurmctld
#   none          not at all: the installer's own tests start from there
# The installer takes published builds from Cedana Cloud, the ones that SLURM_INSTALL_VERSIONS names in its
# environment's terms (e.g. "VERSION=main CEDANA_VERSION=main").
export SLURM_INSTALL="${SLURM_INSTALL:-builds}"
case "$SLURM_INSTALL" in
builds | all-nodes) SLURM_SHARED_INSTALL="${SLURM_SHARED_INSTALL:-true}" ;;
node-by-node | configless | none) SLURM_SHARED_INSTALL="${SLURM_SHARED_INSTALL:-false}" ;;
*) error_log "SLURM_INSTALL is builds, node-by-node, all-nodes, configless or none, not $SLURM_INSTALL" && exit 1 ;;
esac

##############################
# Internal Helpers
##############################

_slurm_compute_containers() {
    local names=()
    for i in $(seq 1 "$COMPUTE_NODES"); do
        names+=("slurm-compute-$(printf '%02d' "$i")")
    done
    echo "${names[@]}"
}

_slurm_login_containers() {
    local names=()
    for i in $(seq 1 "$LOGIN_NODES"); do
        names+=("slurm-login-$(printf '%02d' "$i")")
    done
    echo "${names[@]}"
}

slurm_exec() {
    docker exec "$SLURM_CONTROLLER_CONTAINER" "$@"
}

# Pick the host that should act as the user-facing submission node.
# Login node when at least one is provisioned; controller otherwise.
slurm_submission_container() {
    if [ "${LOGIN_NODES:-0}" -ge 1 ]; then
        echo "slurm-login-01"
    else
        echo "$SLURM_CONTROLLER_CONTAINER"
    fi
}

# Runs a command on the submission host as the submit user. A leading -i passes
# stdin through to it.
slurm_submit_exec() {
    local opts=()

    if [ "${1:-}" = "-i" ]; then
        opts+=(-i)
        shift
    fi
    if [ -n "${SLURM_SUBMIT_USER:-}" ]; then
        opts+=(-u "$SLURM_SUBMIT_USER")
    fi

    docker exec "${opts[@]}" "$(slurm_submission_container)" "$@"
}

_wait_for_port() {
    local container="$1"
    local port="$2"
    local timeout="${3:-30}"
    local elapsed=0

    while [ "$elapsed" -lt "$timeout" ]; do
        if docker exec "$container" bash -c "nc -z localhost $port" 2>/dev/null; then
            return 0
        fi
        sleep 2
        elapsed=$((elapsed + 2))
    done

    error_log "Port $port not open in $container after ${timeout}s"
    return 1
}

_slurm_conf_set() {
    local container="$1"
    local key="$2"
    local value="$3"
    docker exec "$container" bash -c "
        grep -q '^${key}=' /etc/slurm/slurm.conf 2>/dev/null || \
            echo '${key}=${value}' >> /etc/slurm/slurm.conf
    "
}

_log_gpu_debug_state() {
    local container="$1"
    local phase="${2:-state}"

    [ "${GPU:-0}" = "1" ] || return 0

    info_log "[GPU DEBUG][$phase] $container"
    docker exec "$container" bash -lc '
        echo "=== hostname ==="
        hostname || true
        echo "=== nvidia-smi -L ==="
        nvidia-smi -L 2>&1 || true
        echo "=== /dev/nvidia* ==="
        ls -la /dev/nvidia* 2>&1 || true
        echo "=== /etc/slurm/gres.conf ==="
        cat /etc/slurm/gres.conf 2>&1 || true
        echo "=== /etc/slurm/slurm.conf (GPU lines) ==="
        grep -E "^(NodeName|GresTypes|DebugFlags)" /etc/slurm/slurm.conf 2>&1 || true
        echo "=== slurmd -C ==="
        /usr/sbin/slurmd -C 2>&1 || true
        echo "=== slurmd -G ==="
        /usr/sbin/slurmd -G 2>&1 || true
    ' || true
}

##############################
# Service Management
##############################

_svc_restart() {
    local container="$1"
    local name="$2"
    local binary="$3"
    shift 3
    local extra_args=("$@")
    local proc
    proc=$(basename "$binary")

    debug_log "Restarting $name in $container..."

    docker exec "$container" mkdir -p /run/slurmd /run/slurmctld /run/slurmdbd 2>/dev/null || true

    docker exec "$container" systemctl stop "$name" 2>/dev/null || true
    local waited=0
    while [ "$waited" -lt 10 ]; do
        docker exec "$container" pgrep -x "$proc" &>/dev/null || break
        sleep 1
        waited=$((waited + 1))
    done

    # systemctl start returns once the daemon has started (the ansible roles'
    # units are Type=forking), so if it succeeded and the process is there,
    # there is nothing to wait for.
    if docker exec "$container" systemctl start "$name" 2>/dev/null &&
        docker exec "$container" pgrep -x "$proc" &>/dev/null; then
        debug_log "$name started via systemctl in $container"
        return 0
    fi
    sleep 3
    if docker exec "$container" pgrep -x "$proc" &>/dev/null; then
        debug_log "$name started via systemctl in $container"
        return 0
    fi

    docker exec -d \
        -e PATH="/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin" \
        "$container" "$binary" "${extra_args[@]}"
    sleep 3
    if docker exec "$container" pgrep -x "$proc" &>/dev/null; then
        debug_log "$name started directly in $container"
        return 0
    fi

    error_log "$name failed to start in $container"
    docker exec "$container" journalctl -u "$name" --no-pager -n 30 2>/dev/null || true
    docker exec "$container" tail -30 /var/log/slurm/"${name}".log 2>/dev/null || true
    return 1
}

# Copy the controller's SLURM config to the other nodes. /etc/slurm is local
# to each node (not NFS), so every edit made on the controller has to be pushed
# out. Login nodes only get slurm.conf and the overlay it includes (the SPANK
# plugin reaches them through setup). Any extra file names given are pushed to
# compute nodes, and must exist on the controller. Fails if any copy fails, since a node left
# on the old config would still come up ready. On a configless cluster slurmctld hands the .conf files out itself.
_sync_slurm_conf() {
    local compute_containers=() login_containers=()
    # shellcheck disable=SC2207
    compute_containers=($(_slurm_compute_containers))
    if [ "${LOGIN_NODES:-0}" -ge 1 ]; then
        # shellcheck disable=SC2207
        login_containers=($(_slurm_login_containers))
    fi

    local overlay_name
    overlay_name="$(basename "$SLURM_CONF_OVERLAY")"

    debug_log "Syncing controller's /etc/slurm/*.conf to compute nodes (slurm.conf only to login)..."
    local conf c targets
    for conf in slurm.conf cgroup.conf plugstack.conf "$overlay_name" "$@"; do
        [[ "$SLURM_INSTALL" != configless || "$conf" != *.conf ]] || continue
        if ! docker exec "$SLURM_CONTROLLER_CONTAINER" test -f "/etc/slurm/${conf}" 2>/dev/null; then
            case " $* " in
            *" $conf "*)
                error_log "/etc/slurm/${conf} not found on $SLURM_CONTROLLER_CONTAINER"
                return 1
                ;;
            esac
            continue
        fi

        targets=("${compute_containers[@]}")
        if [ "$conf" = "slurm.conf" ] || [ "$conf" = "$overlay_name" ]; then
            targets+=("${login_containers[@]}")
        fi

        local tmpfile="/tmp/slurm-${conf}.sync.$$"
        docker cp "${SLURM_CONTROLLER_CONTAINER}:/etc/slurm/${conf}" "$tmpfile" || {
            error_log "Failed to copy /etc/slurm/${conf} from $SLURM_CONTROLLER_CONTAINER"
            rm -f "$tmpfile"
            return 1
        }
        for c in "${targets[@]}"; do
            docker cp "$tmpfile" "${c}:/etc/slurm/${conf}" || {
                error_log "Failed to copy /etc/slurm/${conf} to $c"
                rm -f "$tmpfile"
                return 1
            }
        done
        rm -f "$tmpfile"
    done
}

# Restart slurmctld, then slurmd on the controller and every compute node, so
# they reread their config.
_restart_slurm_daemons() {
    local compute_containers=()
    # shellcheck disable=SC2207
    compute_containers=($(_slurm_compute_containers))

    _svc_restart "$SLURM_CONTROLLER_CONTAINER" slurmctld /usr/sbin/slurmctld ||
        {
            error_log "Failed to restart slurmctld"
            return 1
        }
    _svc_restart "$SLURM_CONTROLLER_CONTAINER" slurmd /usr/sbin/slurmd ||
        {
            error_log "Failed to restart controller slurmd"
            return 1
        }
    _log_gpu_debug_state "$SLURM_CONTROLLER_CONTAINER" "post-controller-slurmd-restart"
    for c in "${compute_containers[@]}"; do
        _svc_restart "$c" slurmd /usr/sbin/slurmd ||
            {
                error_log "Failed to restart slurmd on $c"
                return 1
            }
        _log_gpu_debug_state "$c" "post-slurmd-restart"
    done
    sleep 5

    if [ "${GPU:-0}" = "1" ]; then
        debug_log "Clearing transient GPU drain state after SLURM restarts..."
        for c in "${compute_containers[@]}"; do
            local node_hostname
            node_hostname=$(docker exec "$c" hostname)
            # slurmctld may briefly drain the node while it still sees the
            # pre-restart registration without GRES; clear that once slurmd is back.
            slurm_exec scontrol update NodeName="$node_hostname" State=RESUME \
                >/dev/null 2>&1 || true
        done
    fi
}

##############################
# Cluster Setup
##############################

setup_slurm_cluster() {
    local ansible_dir="${CEDANA_SLURM_DIR}/ansible"

    info_log "Setting up SLURM cluster via docker-deploy.sh..."

    if ! command -v docker &>/dev/null; then
        error_log "Docker CLI not found. Ensure /var/run/docker.sock is mounted."
        return 1
    fi

    # Use a YAML file for extra vars so booleans stay booleans (not strings).
    # `-e key=value` on the CLI treats the value as string "false", which is
    # truthy in Jinja `when:`.
    local vars_file="/tmp/cedana-slurm-vars-$$.yml"
    cat >"$vars_file" <<EOF
slurm_cluster_name: cedana_test_cluster
slurm_accounting_enabled: false
nfs_shared_install: $SLURM_SHARED_INSTALL
cedana_install: false # install_cedana_in_slurm and the installer's tests do it
EOF

    # SLURM is built from source by the ansible role, and the SPANK ABI is
    # version-locked, so this must match the version the plugins were built for.
    if [ -n "${SLURM_VERSION:-}" ]; then
        echo "slurm_version: \"${SLURM_VERSION}\"" >>"$vars_file"
        info_log "Pinning cluster SLURM version to ${SLURM_VERSION}"
    fi

    if [ "${NFS_ROOT_SQUASH:-1}" = "0" ]; then
        cat >>"$vars_file" <<'EOF'
nfs_v4_root_export_options: "ro,fsid=0,crossmnt,no_subtree_check,no_root_squash"
nfs_export_options: "rw,sync,no_subtree_check,no_root_squash"
EOF
        info_log "NFS configured with no_root_squash"
    fi

    local rc=0
    pushd "$ansible_dir" >/dev/null || return 1
    if COMPUTE_NODES="$COMPUTE_NODES" \
        LOGIN_NODES="$LOGIN_NODES" \
        ANSIBLE_EXTRA_ARGS="-e @${vars_file}" \
        ANSIBLE_SKIP_TAGS="cedana" bash docker-deploy.sh >&"${OUTPUT_FD}" 2>&1; then
        rc=0
    else
        rc=$?
    fi
    popd >/dev/null || return 1
    rm -f "$vars_file"

    if [ "$rc" -ne 0 ]; then
        error_log "docker-deploy.sh failed (exit $rc)"
        return 1
    fi

    [ "$SLURM_INSTALL" != configless ] || _make_slurm_configless || return 1
    info_log "SLURM cluster is ready"
}

# Takes SLURM's configuration from every node but the controller, whose slurmctld hands it out: slurmd
# asks for it, and on a login node sackd does.
_make_slurm_configless() {
    local c server
    info_log "Making the SLURM cluster configless..."
    server="$(docker exec "$SLURM_CONTROLLER_CONTAINER" hostname -s)"
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" SlurmctldParameters enable_configless
    _svc_restart "$SLURM_CONTROLLER_CONTAINER" slurmctld /usr/sbin/slurmctld || return 1
    for c in $(_slurm_compute_containers); do
        docker exec "$c" bash -c 'rm -rf /etc/slurm/*.conf && echo "SLURMD_OPTIONS=--conf-server=$1" >>/etc/default/slurmd' _ "$server" &&
            _svc_restart "$c" slurmd /usr/sbin/slurmd "--conf-server=$server" || return 1
    done
    for c in $(_slurm_login_containers); do
        docker exec "$c" bash -c 'rm -rf /etc/slurm/*.conf && echo "SACKD_OPTIONS=--conf-server=$1" >>/etc/default/sackd && systemctl start sackd &&
            for _ in $(seq 30); do sinfo >/dev/null 2>&1 && exit 0; sleep 1; done; exit 1' _ "$server" || {
            error_log "$c got no configuration from slurmctld"
            return 1
        }
    done
}

teardown_slurm_cluster() {
    debug_log "Tearing down SLURM cluster (Docker containers)..."
    # The NFS clients before their server, the controller: a process that has a file open over NFS
    # (the daemon, the helper) can't exit once the server is gone, and its container is stuck.
    # shellcheck disable=SC2046
    docker rm -f \
        $(seq 1 "$COMPUTE_NODES" | xargs -I{} printf 'slurm-compute-%02d ' {}) \
        $(seq 1 "$LOGIN_NODES" | xargs -I{} printf 'slurm-login-%02d ' {}) 2>/dev/null || true
    docker rm -f "$SLURM_CONTROLLER_CONTAINER" 2>/dev/null || true
    docker network rm slurm-net 2>/dev/null || true
}

##############################
# SLURM Accounting Setup
##############################

setup_slurm_accounting() {
    info_log "Setting up SLURM accounting (MariaDB + slurmdbd)..."

    local mysql_root_password="${SLURM_MYSQL_ROOT_PASSWORD:-slurmroot123}"
    local slurm_db_name="${SLURM_DB_NAME:-slurm_acct_db}"
    local slurm_db_user="${SLURM_DB_USER:-slurm}"
    local slurm_db_pass="${SLURM_DB_PASSWORD:-slurmdb123}"

    debug_log "[1/7] Installing MariaDB..."
    # The prebaked node image (cedana-slurm's docker/slurm-node.Dockerfile)
    # already has these.
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        if ! dpkg -s mariadb-server python3-pymysql netcat-openbsd >/dev/null 2>&1; then
            apt-get update -qq
            DEBIAN_FRONTEND=noninteractive apt-get install -y -qq mariadb-server python3-pymysql netcat-openbsd
        fi
        mkdir -p /var/run/mysqld
        chown mysql:mysql /var/run/mysqld
    " || {
        error_log "Failed to install MariaDB"
        return 1
    }

    # slurmdbd warns without these innodb settings
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        cat >> /etc/mysql/mariadb.conf.d/50-server.cnf << 'EOF'
innodb_buffer_pool_size = 128M
innodb_lock_wait_timeout = 900
EOF
    " || true # non-fatal; defaults still work

    debug_log "[2/7] Starting MariaDB..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        if [ ! -d /var/lib/mysql/mysql ]; then
            mysql_install_db --user=mysql --basedir=/usr --datadir=/var/lib/mysql 2>/dev/null || true
        fi
        mysqld_safe --bind-address=127.0.0.1 --skip-networking=0 &
        for i in \$(seq 1 30); do
            mysqladmin ping --silent 2>/dev/null && break
            sleep 1
        done
        mysqladmin ping --silent 2>/dev/null || { echo 'MariaDB did not start'; exit 1; }
    " || {
        error_log "Failed to start MariaDB"
        return 1
    }

    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        mysql -u root --connect-expired-password -e \"
            ALTER USER 'root'@'localhost' IDENTIFIED BY '${mysql_root_password}';
            FLUSH PRIVILEGES;
        \" 2>/dev/null || \
        mysql -u root -p'${mysql_root_password}' -e 'SELECT 1;' 2>/dev/null || {
            echo 'ERROR: Cannot authenticate to MariaDB as root' >&2
            exit 1
        }
    " || {
        error_log "Failed to configure MariaDB root password"
        return 1
    }

    debug_log "[3/7] Creating SLURM accounting database..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        mysql -u root -p'${mysql_root_password}' << 'SQL'
CREATE DATABASE IF NOT EXISTS \`${slurm_db_name}\`;
CREATE USER IF NOT EXISTS '${slurm_db_user}'@'localhost' IDENTIFIED BY '${slurm_db_pass}';
CREATE USER IF NOT EXISTS '${slurm_db_user}'@'127.0.0.1' IDENTIFIED BY '${slurm_db_pass}';
GRANT ALL PRIVILEGES ON \`${slurm_db_name}\`.* TO '${slurm_db_user}'@'localhost';
GRANT ALL PRIVILEGES ON \`${slurm_db_name}\`.* TO '${slurm_db_user}'@'127.0.0.1';
FLUSH PRIVILEGES;
SQL
    " || {
        error_log "Failed to create SLURM accounting database"
        return 1
    }

    debug_log "[4/7] Verifying slurmdbd binary..."
    if ! docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "test -x /usr/sbin/slurmdbd" 2>/dev/null; then
        error_log "slurmdbd binary not found at /usr/sbin/slurmdbd"
        return 1
    fi

    local slurmdbd_ver
    slurmdbd_ver=$(docker exec "$SLURM_CONTROLLER_CONTAINER" \
        bash -c "/usr/sbin/slurmdbd -V 2>&1 | head -1 | awk '{print \$NF}'" 2>/dev/null || true)
    debug_log "slurmdbd version: ${slurmdbd_ver:-unknown}"

    debug_log "[5/7] Writing configuration files..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        mkdir -p /etc/slurm /var/log/slurm /var/run/slurmdbd
        cat > /etc/slurm/slurmdbd.conf << EOF
AuthType=auth/munge
DbdAddr=localhost
DbdHost=localhost
DbdPort=6819
SlurmUser=slurm
DebugLevel=4
LogFile=/var/log/slurm/slurmdbd.log
PidFile=/var/run/slurmdbd/slurmdbd.pid

StorageType=accounting_storage/mysql
StorageHost=localhost
StoragePort=3306
StorageUser=${slurm_db_user}
StoragePass=${slurm_db_pass}
StorageLoc=${slurm_db_name}
EOF
        chown slurm:slurm /etc/slurm/slurmdbd.conf
        chmod 600 /etc/slurm/slurmdbd.conf
        chown slurm:slurm /var/run/slurmdbd
    " || {
        error_log "Failed to write slurmdbd.conf"
        return 1
    }

    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" "AccountingStorageType" "accounting_storage/slurmdbd"
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" "AccountingStorageHost" "localhost"
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" "AccountingStoragePort" "6819"
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" "JobCompType" "jobcomp/none"
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" "JobAcctGatherType" "jobacct_gather/none"
    # Enforcement is added in step 7, after cluster/account/user records exist

    debug_log "[6/7] Starting slurmdbd..."
    docker exec -d "$SLURM_CONTROLLER_CONTAINER" slurmdbd -D
    _wait_for_port "$SLURM_CONTROLLER_CONTAINER" 6819 60 ||
        {
            error_log "slurmdbd did not open port 6819 in time"
            docker exec "$SLURM_CONTROLLER_CONTAINER" \
                tail -30 /var/log/slurm/slurmdbd.log 2>/dev/null || true
            return 1
        }

    debug_log "[7/7] Starting slurmctld and seeding accounting records..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        mkdir -p /var/spool/slurmctld /var/spool/slurmd
        chown slurm:slurm /var/spool/slurmctld /var/spool/slurmd
    " || true

    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        STATE_DIR=\$(awk -F= '/^StateSaveLocation/{gsub(/[[:space:]]/, \"\", \$2); print \$2; exit}' \
            /etc/slurm/slurm.conf 2>/dev/null)
        STATE_DIR=\"\${STATE_DIR:-/var/spool/slurm/ctld}\"
        rm -f \"\${STATE_DIR}/clustername\"
        echo \"Cleared stale ClusterID from \${STATE_DIR}/clustername\"
    " || true

    _svc_restart "$SLURM_CONTROLLER_CONTAINER" slurmctld /usr/sbin/slurmctld ||
        {
            error_log "Failed to start slurmctld"
            return 1
        }

    debug_log "Waiting for sacctmgr to reach slurmdbd (up to 90s)..."
    local slurmdbd_ready=false
    for i in $(seq 1 45); do
        if slurm_exec sacctmgr show cluster -n 2>/dev/null; then
            slurmdbd_ready=true
            break
        fi
        sleep 2
    done

    if [ "$slurmdbd_ready" = false ]; then
        error_log "sacctmgr could not reach slurmdbd after 90 seconds"
        error_log "--- slurmdbd.log (last 30 lines) ---"
        docker exec "$SLURM_CONTROLLER_CONTAINER" tail -30 /var/log/slurm/slurmdbd.log 2>/dev/null || true
        error_log "--- slurmctld.log (last 30 lines) ---"
        docker exec "$SLURM_CONTROLLER_CONTAINER" tail -30 /var/log/slurm/slurmctld.log 2>/dev/null || true
        return 1
    fi

    # The default account below gets an association on every cluster slurmdbd
    # knows, so slurmctld must have registered its own by then (or, with
    # enforcement on, its jobs are rejected). This used to be a fixed 5s sleep
    # after the restart; if it never shows up, go on after about as long.
    local cluster_name
    cluster_name=$(docker exec "$SLURM_CONTROLLER_CONTAINER" \
        awk -F= '/^ClusterName/{gsub(/[[:space:]]/, "", $2); print $2; exit}' /etc/slurm/slurm.conf 2>/dev/null || true)
    if [ -n "$cluster_name" ]; then
        for i in $(seq 1 10); do
            slurm_exec sacctmgr -n -P show cluster format=cluster 2>/dev/null |
                grep -qixF "$cluster_name" && break
            sleep 0.5
        done
    else
        sleep 5
    fi

    slurm_exec sacctmgr -i add cluster cluster 2>/dev/null || true
    slurm_exec sacctmgr -i add account default \
        Description="Default Account" Organization="default" 2>/dev/null || true
    slurm_exec sacctmgr -i add user root \
        Account=default AdminLevel=Admin 2>/dev/null || true

    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" \
        "AccountingStorageEnforce" "associations,limits,qos"

    _svc_restart "$SLURM_CONTROLLER_CONTAINER" slurmctld /usr/sbin/slurmctld ||
        {
            error_log "Failed to restart slurmctld with accounting enforcement"
            return 1
        }

    info_log "SLURM accounting setup complete"
}

##############################
# Cluster Readiness
##############################

wait_for_slurm_ready() {
    local timeout="${1:-120}"
    local elapsed=0

    info_log "Waiting for SLURM nodes to be ready (timeout ${timeout}s)..."

    while [ "$elapsed" -lt "$timeout" ]; do
        local node_state
        if ! node_state=$(slurm_exec sinfo -h -o '%T' 2>/dev/null | head -1); then
            node_state=""
        fi
        debug_log "  [${elapsed}s] node state: ${node_state:-<no response>}"

        if echo "$node_state" | grep -qiE 'idle|mixed|alloc'; then
            debug_log "SLURM nodes are ready"
            slurm_exec sinfo
            return 0
        fi
        sleep 5
        elapsed=$((elapsed + 5))
    done

    error_log "SLURM not ready after ${timeout}s — dumping diagnostics"
    echo "=== sinfo ==="
    slurm_exec sinfo 2>/dev/null || echo "(sinfo unavailable)"
    echo "=== scontrol show nodes ==="
    slurm_exec scontrol show nodes 2>/dev/null || echo "(scontrol unavailable)"
    if [ "${GPU:-0}" = "1" ]; then
        for c in $(_slurm_compute_containers); do
            _log_gpu_debug_state "$c" "slurm-not-ready"
        done
    fi
    echo "=== running SLURM processes ==="
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        pgrep -xa 'slurmctld|slurmd|slurmdbd|munged' 2>/dev/null || echo "(none)"
    echo "=== slurmctld.log (last 40 lines) ==="
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        tail -40 /var/log/slurm/slurmctld.log 2>/dev/null || true
    echo "=== slurmd.log on compute nodes (last 40 lines) ==="
    for c in $(_slurm_compute_containers); do
        echo "--- $c ---"
        docker exec "$c" tail -40 /var/log/slurm/slurmd.log 2>/dev/null ||
            echo "(log unavailable on $c)"
    done
    echo "=== munged.log (last 20 lines) ==="
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        tail -20 /var/log/munge/munged.log 2>/dev/null || true
    return 1
}

##############################
# SLURM Config Overlay
##############################

# Tests that need a different SLURM config layer it over the baseline instead
# of editing slurm.conf. slurm.conf ends with an Include of the overlay, and for
# a key set more than once SLURM uses the latest value, so the overlay wins.
# Empty, it changes nothing.
SLURM_CONF_OVERLAY="/etc/slurm/overlay.conf"
# Names of the extra files (e.g. job_container.conf) the overlay installed into
# /etc/slurm, so a reset knows what to remove.
SLURM_CONF_OVERLAY_FILES="/etc/slurm/overlay.files"

# Make the overlay Include the last line of the controller's slurm.conf, moving
# it there if something has appended settings after it.
_slurm_conf_include_overlay() {
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        set -euo pipefail
        touch '$SLURM_CONF_OVERLAY' '$SLURM_CONF_OVERLAY_FILES'
        # By its name alone: slurmctld sends a configless node the files that are beside slurm.conf
        sed -i '\|^Include $(basename "$SLURM_CONF_OVERLAY")\$|d' /etc/slurm/slurm.conf
        echo 'Include $(basename "$SLURM_CONF_OVERLAY")' >> /etc/slurm/slurm.conf
    " || {
        error_log "Failed to include $SLURM_CONF_OVERLAY in slurm.conf"
        return 1
    }
}

# Cancel every job in the queue and wait for it to drain. Changing SLURM's
# config under running jobs can break them, and a job left over from an
# earlier test would otherwise run under the new config.
_slurm_cancel_all_jobs() {
    local jobs
    jobs="$(slurm_exec squeue -h -o '%i' 2>/dev/null | tr '\n' ' ')"
    [ -n "${jobs// /}" ] || return 0

    warn_log "Cancelling leftover SLURM jobs before reconfiguring: $jobs"
    # shellcheck disable=SC2086
    slurm_exec scancel $jobs 2>/dev/null || true

    # Cancelled jobs stay listed while they complete, up to KillWait (30s).
    local waited=0
    while [ "$waited" -lt 120 ]; do
        [ -z "$(slurm_exec squeue -h -o '%i' 2>/dev/null)" ] && return 0
        sleep 2
        waited=$((waited + 2))
    done

    error_log "SLURM jobs still queued ${waited}s after cancelling them"
    slurm_exec squeue 2>/dev/null || true
    return 1
}

# Apply a SLURM config overlay: the slurm.conf fragment on stdin, plus any extra
# config files given as paths, which are installed into /etc/slurm under their
# basename. Replaces any overlay already applied. Restarts SLURM.
#
#   slurm_conf_overlay_apply "$BATS_FILE_TMPDIR/job_container.conf" <<'EOF'
#   JobContainerType=job_container/tmpfs
#   EOF
slurm_conf_overlay_apply() {
    local fragment f name
    local names=()
    fragment="$(cat)"

    for f in "$@"; do
        name="$(basename "$f")"
        case "$name" in
        slurm.conf | cgroup.conf | plugstack.conf | gres.conf | slurmdbd.conf | \
            "$(basename "$SLURM_CONF_OVERLAY")" | "$(basename "$SLURM_CONF_OVERLAY_FILES")")
            # A reset deletes these files, so they cannot be baseline config.
            error_log "Overlay file $name would replace baseline SLURM config"
            return 1
            ;;
        esac
        [ -f "$f" ] || {
            error_log "Overlay file $f not found"
            return 1
        }
        names+=("$name")
    done

    info_log "Applying SLURM config overlay${names[*]:+ (with ${names[*]})}..."
    printf '%s\n' "$fragment" >&"${OUTPUT_FD}"

    _slurm_cancel_all_jobs || return 1

    # Record the files before installing any, so a reset removes whatever part
    # of them got installed if this fails partway. Added to what is recorded
    # already, which a reset has not removed yet.
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        sh -c 'out="$1"; shift; { cat "$out" 2>/dev/null; for n; do echo "$n"; done; } | sort -u > "$out.new" && mv "$out.new" "$out"' \
        _ "$SLURM_CONF_OVERLAY_FILES" "${names[@]}" || {
        error_log "Failed to record overlay files in $SLURM_CONF_OVERLAY_FILES"
        return 1
    }

    printf '%s\n' "$fragment" |
        docker exec -i "$SLURM_CONTROLLER_CONTAINER" sh -c 'cat > "$1"' _ "$SLURM_CONF_OVERLAY" || {
        error_log "Failed to write $SLURM_CONF_OVERLAY"
        return 1
    }
    for f in "$@"; do
        docker exec -i "$SLURM_CONTROLLER_CONTAINER" \
            sh -c 'cat > "$1"' _ "/etc/slurm/$(basename "$f")" <"$f" || {
            error_log "Failed to install $(basename "$f") into /etc/slurm"
            return 1
        }
    done

    _slurm_conf_include_overlay || return 1
    _sync_slurm_conf "${names[@]}" || return 1
    _restart_slurm_daemons || return 1
    wait_for_slurm_ready 180
}

# Remove the overlay applied by slurm_conf_overlay_apply, returning SLURM to its
# baseline config. Restarts SLURM.
slurm_conf_overlay_reset() {
    info_log "Resetting SLURM config overlay..."

    _slurm_cancel_all_jobs || return 1

    local names=()
    read -ra names <<<"$(docker exec "$SLURM_CONTROLLER_CONTAINER" \
        cat "$SLURM_CONF_OVERLAY_FILES" 2>/dev/null | tr '\n' ' ')"

    if [ "${#names[@]}" -gt 0 ]; then
        local c
        for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
            docker exec "$c" sh -c 'cd /etc/slurm && rm -f -- "$@"' _ "${names[@]}" || {
                error_log "Failed to remove overlay files from $c"
                return 1
            }
        done
    fi
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        sh -c 'echo "# none" > "$1" && : > "$2"' _ "$SLURM_CONF_OVERLAY" "$SLURM_CONF_OVERLAY_FILES" || {
        error_log "Failed to clear $SLURM_CONF_OVERLAY"
        return 1
    }

    _sync_slurm_conf || return 1
    _restart_slurm_daemons || return 1
    wait_for_slurm_ready 180
}

# Print the value SLURM is actually running with for a key, as reported by
# `scontrol show config` (empty if the key is not reported).
slurm_conf_value() {
    local key="$1"
    slurm_exec scontrol show config 2>/dev/null |
        awk -v key="$key" '$1 == key { sub(/^[^=]*=[[:space:]]*/, ""); print; exit }'
}

##############################
# Cedana Installation
##############################

# Install a host file onto the controller; compute nodes inherit it over NFS.
# Staging is required: /usr/local/{bin,lib} are tmpfs mounts, and a direct
# docker cp lands in the image layer underneath them where nothing can see it.
_install_into_controller() {
    local src="$1" dest="$2" mode="$3"
    local stage="$CEDANA_INSTALL_STAGE"
    local name
    name="$(basename "$dest")"

    docker cp "$src" "${SLURM_CONTROLLER_CONTAINER}:${stage}/${name}" &&
        docker exec "$SLURM_CONTROLLER_CONTAINER" \
            install -m "$mode" "${stage}/${name}" "$dest" || {
        error_log "Failed to install ${name} into $SLURM_CONTROLLER_CONTAINER"
        return 1
    }
}

# Point SLURM at the GPUs on each compute node. Called by
# install_cedana_in_slurm once the binaries are in place.
_configure_slurm_gres() {
    [ "${GPU:-0}" = "1" ] || return 0

    local compute_containers=()
    # shellcheck disable=SC2207
    compute_containers=($(_slurm_compute_containers))

    debug_log "Configuring SLURM GPU GRES resources..."
    for c in "${compute_containers[@]}"; do
        local gpu_count
        gpu_count=$(docker exec "$c" bash -c 'ls -1 /dev/nvidia[0-9]* 2>/dev/null | wc -l' || echo "0")
        if [ "$gpu_count" -eq 0 ]; then
            error_log "GPU test requested but no /dev/nvidia* devices were found in $c"
            docker exec "$c" bash -c 'ls -la /dev/nvidia* 2>/dev/null || true; nvidia-smi -L 2>/dev/null || true' || true
            return 1
        fi
        debug_log "Detected $gpu_count GPU(s) on $c"

        local node_hostname
        node_hostname=$(docker exec "$c" hostname)

        # AutoDetect=nvidia needs SLURM built against NVML, which the
        # ansible role does not do; enumerate the devices instead.
        docker exec "$c" bash -c '
            mkdir -p /etc/slurm
            : > /etc/slurm/gres.conf
            for dev in /dev/nvidia[0-9]*; do
                [ -e "$dev" ] || continue
                echo "Name=gpu File=$dev" >> /etc/slurm/gres.conf
            done
            cat /etc/slurm/gres.conf
        ' || {
            error_log "Failed to write gres.conf on $c"
            return 1
        }

        _log_gpu_debug_state "$c" "post-gres-config"

        # Untyped, matching gres.conf: a type slurmd cannot match makes it
        # drop the devices and register zero GPUs.
        docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
            set -euo pipefail
            SLURM_CONF=\"\${SLURM_CONF:-/etc/slurm/slurm.conf}\"

            grep -q '^GresTypes=' \"\$SLURM_CONF\" || \
                echo 'GresTypes=gpu' >> \"\$SLURM_CONF\"
            grep -q '^DebugFlags=.*NO_CONF_HASH' \"\$SLURM_CONF\" || \
                echo 'DebugFlags=NO_CONF_HASH' >> \"\$SLURM_CONF\"

            if grep -q '^NodeName=$node_hostname' \"\$SLURM_CONF\"; then
                if grep '^NodeName=$node_hostname' \"\$SLURM_CONF\" | grep -q 'Gres='; then
                    sed -i 's|^\(NodeName=$node_hostname.*\) Gres=[^[:space:]]*|\1 Gres=gpu:$gpu_count|' \"\$SLURM_CONF\"
                else
                    sed -i 's|^\(NodeName=$node_hostname.*\)|\1 Gres=gpu:$gpu_count|' \"\$SLURM_CONF\"
                fi
            fi
            echo 'GRES config updated for $node_hostname'
        " || {
            error_log "Failed to update slurm.conf GRES on controller for $c"
            return 1
        }
    done

    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        mkdir -p /etc/slurm
        test -f /etc/slurm/gres.conf || echo '' > /etc/slurm/gres.conf
    "

    for c in "${compute_containers[@]}"; do
        _log_gpu_debug_state "$c" "post-gres-config-pre-sync"
    done
}

# Add the priority tiers and GraceTime the preemption tests need.
_configure_slurm_preemption() {
    [ "${PREEMPT:-0}" = "1" ] || return 0

    debug_log "Configuring SLURM partition preemption (PREEMPT=1)..."
    local preempt_grace="${PREEMPT_GRACE_TIME:-120}"
    docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c "
        set -euo pipefail
        SLURM_CONF=\"\${SLURM_CONF:-/etc/slurm/slurm.conf}\"

        grep -q '^PreemptType=' \"\$SLURM_CONF\" || echo 'PreemptType=preempt/partition_prio' >> \"\$SLURM_CONF\"
        grep -q '^PreemptMode=' \"\$SLURM_CONF\" || echo 'PreemptMode=REQUEUE' >> \"\$SLURM_CONF\"
        grep -q '^PreemptParameters=' \"\$SLURM_CONF\" || echo 'PreemptParameters=send_user_signal' >> \"\$SLURM_CONF\"
        grep -q '^SchedulerParameters=' \"\$SLURM_CONF\" || echo 'SchedulerParameters=preempt_reorder_count=100,preempt_strict_order' >> \"\$SLURM_CONF\"

        if grep -q '^PartitionName=debug' \"\$SLURM_CONF\"; then
            grep '^PartitionName=debug' \"\$SLURM_CONF\" | grep -q 'PriorityTier=' || sed -i 's|^\(PartitionName=debug .*\)|\1 PriorityTier=1|' \"\$SLURM_CONF\"
            grep '^PartitionName=debug' \"\$SLURM_CONF\" | grep -q 'PreemptMode=' || sed -i 's|^\(PartitionName=debug .*\)|\1 PreemptMode=REQUEUE|' \"\$SLURM_CONF\"
            grep '^PartitionName=debug' \"\$SLURM_CONF\" | grep -q 'GraceTime=' || sed -i 's|^\(PartitionName=debug .*\)|\1 GraceTime=${preempt_grace}|' \"\$SLURM_CONF\"
        fi

        if ! grep -q '^PartitionName=high ' \"\$SLURM_CONF\"; then
            nodes=\$(grep '^PartitionName=debug' \"\$SLURM_CONF\" | grep -oE 'Nodes=[^[:space:]]+' | head -1 | cut -d= -f2)
            echo \"PartitionName=high Nodes=\${nodes:-ALL} MaxTime=INFINITE State=UP PreemptMode=CANCEL PriorityTier=2\" >> \"\$SLURM_CONF\"
        fi

        echo '--- preemption config ---'
        grep -E '^(PreemptType|PreemptMode|PreemptParameters|SchedulerParameters|PartitionName)' \"\$SLURM_CONF\"
    " >&"${OUTPUT_FD}" 2>&1 || {
        error_log "Failed to configure SLURM preemption on controller"
        return 1
    }
}

# Installs Cedana as SLURM_INSTALL says, on a cluster configured for the tests.
install_cedana_in_slurm() {
    _configure_slurm || return 1
    info_log "Installing Cedana into the SLURM cluster ($SLURM_INSTALL)..."
    case "$SLURM_INSTALL" in
    none) return 0 ;;
    builds) _install_cedana_builds ;;
    *)
        CEDANA_CLOUD_ENROLLMENT_TOKEN="${CEDANA_CLOUD_ENROLLMENT_TOKEN:-$(cloud_enrollment_token)}"
        run_slurm_installer "CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN CEDANA_CLUSTER_NAME=test-slurm-$(unix_nano) CEDANA_CHECKPOINT_DIR=$SLURM_SPOKE_STORAGE"
        ;;
    esac || return 1
    _verify_cedana_in_slurm || return 1
    wait_for_slurm_helpers 120 || return 1
    info_log "Cedana installed and SLURM cluster is ready"
}

# What the tests need of SLURM itself, before Cedana is there.
_configure_slurm() {
    _configure_slurm_gres || return 1
    _configure_slurm_preemption || return 1
    _slurm_conf_set "$SLURM_CONTROLLER_CONTAINER" DebugFlags NO_CONF_HASH

    debug_log "Adding empty SLURM config overlay (see slurm_conf_overlay_apply)..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        sh -c 'echo "# none" > "$1" && : > "$2"' _ "$SLURM_CONF_OVERLAY" "$SLURM_CONF_OVERLAY_FILES" || {
        error_log "Failed to create $SLURM_CONF_OVERLAY"
        return 1
    }
    _slurm_conf_include_overlay || return 1
    _sync_slurm_conf || return 1
    _restart_slurm_daemons || return 1
    wait_for_slurm_ready 180
}

# Runs cedana-slurm's installer on one node, as an operator pipes it from Cedana Cloud.
#   slurm_installer <container> <settings, as "NAME=value ..."> [argument...]
slurm_installer() {
    local c="$1" script=/tmp/cedana-slurm-installer.sh env=() version
    read -r -a env <<<"$SLURM_INSTALL_VERSIONS CEDANA_PLUGINS_BUILDS=alpha $2"
    shift 2
    if [ ! -s "$script" ]; then
        version="$(tr ' ' '\n' <<<"$SLURM_INSTALL_VERSIONS" | sed -n 's/^VERSION=//p')"
        curl -fsSL --retry 5 --retry-all-errors "$CEDANA_CLOUD_URL/install/slurm?version=$version&build=alpha" -o "$script" || return 1
    fi
    docker exec -i "$c" env "${env[@]}" bash -s -- "$@" <"$script"
}

# Installs Cedana on every node, or upgrades it, in the way of SLURM_INSTALL.
#   run_slurm_installer <settings, as "NAME=value ...">
run_slurm_installer() {
    local spoke c settings others=()
    spoke="$(slurm_spoke_container)"
    settings="CEDANA_LOG_LEVEL=${CEDANA_LOG_LEVEL:-debug} CEDANA_CHECKPOINT_COMPRESSION=${CEDANA_CHECKPOINT_COMPRESSION:-none}"
    settings+=" CEDANA_GPU_DEDUP_ENABLED=${CEDANA_GPU_DEDUP_ENABLED:-false} CEDANA_SLURM_UNPRIVILEGED=${CEDANA_SLURM_UNPRIVILEGED:-0} $1"
    _make_slurm_storage || return 1
    case "$SLURM_INSTALL" in
    node-by-node)
        slurm_installer "$spoke" "$settings" || return 1
        others=("$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers))
        ;;
    configless)
        # The one step on the slurmctld node, which the installer asks for
        docker exec "$SLURM_CONTROLLER_CONTAINER" bash -c 'line="include /etc/cedana/plugstack*.conf"
            grep -qsxF "$line" /etc/slurm/plugstack.conf || { echo "$line" >>/etc/slurm/plugstack.conf && scontrol reconfigure && sleep 3; }' || return 1
        slurm_installer "$spoke" "$settings" --all-nodes || return 1
        ;;
    *) slurm_installer "$spoke" "$settings" --all-nodes || return 1 ;;
    esac
    for c in "${others[@]}" $(_slurm_login_containers); do
        [ "$c" = "$spoke" ] || slurm_installer "$c" "$settings" --spoke "$spoke" || return 1
    done
} >&"${OUTPUT_FD}" 2>&1

# Makes the directory the nodes keep checkpoints in, where a job's user writes when unprivileged.
_make_slurm_storage() {
    local c
    [[ "$SLURM_SPOKE_STORAGE" == /* ]] || return 0
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers); do
        docker exec "$c" install -d -m 1777 "$SLURM_SPOKE_STORAGE" || return 1
    done
}

# Takes an installed Cedana off the cluster again, whatever jobs a test left.
uninstall_cedana_from_slurm() {
    local c spoke
    case "$SLURM_INSTALL" in builds | none) return 0 ;; esac
    spoke="$(slurm_spoke_container)"
    for c in $(_slurm_login_containers); do
        [ "$c" = "$spoke" ] || slurm_installer "$c" "" --uninstall --force || return 1
    done
    slurm_installer "$spoke" "" --uninstall --all-nodes --force || return 1
    for c in "$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers) $(_slurm_login_containers); do
        slurm_cedana_left "$c" && {
            error_log "$c still has something of Cedana's"
            return 1
        }
    done
    return 0
}

# Prints what of Cedana's a node has, and fails if that is nothing.
slurm_cedana_left() {
    docker exec "$1" bash -c '{ ls -d /etc/cedana /usr/local/bin/*cedana* /usr/local/bin/criu /usr/local/lib/*cedana* /usr/local/sbin/cedana-spoke \
        /usr/libexec/cedana /etc/systemd/system/cedana*; grep -Hs "spank_cedana" /etc/slurm/plugstack.conf; pgrep -ax "cedana|cedana-slurm|cedana-spoke"; } 2>/dev/null | grep .'
}

# Copies this run's builds into the shared /usr/local, starts the spoke and sets every node up.
_install_cedana_builds() {
    local all_containers=("$SLURM_CONTROLLER_CONTAINER")
    local compute_containers=()
    # shellcheck disable=SC2207
    compute_containers=($(_slurm_compute_containers))
    all_containers+=("${compute_containers[@]}")
    # Login nodes submit jobs, so they get spank_cedana.so too (sbatch loads it).
    local login_containers=()
    if [ "${LOGIN_NODES:-0}" -ge 1 ]; then
        # shellcheck disable=SC2207
        login_containers=($(_slurm_login_containers))
    fi

    debug_log "Installing CRIU runtime dependencies..."
    # The prebaked node image (cedana-slurm's docker/slurm-node.Dockerfile)
    # already has these.
    local criu_deps=(
        libprotobuf-c1 libnet1 libgnutls30 libnl-3-200
        libbsd0 libcap2 libcap2-bin libnftables1 iptables
        python3 python3-pip python3-venv
        curl jq
    )
    for c in "${all_containers[@]}"; do
        docker exec "$c" bash -c "
            dpkg -s ${criu_deps[*]} >/dev/null 2>&1 && exit 0
            apt-get update -qq
            apt-get install -y -qq ${criu_deps[*]}
        " || {
            error_log "Failed to install dependencies in $c"
            return 1
        }
    done

    # NFS root_squash: writes to /usr/local/{bin,lib} must happen on the
    # controller; compute nodes inherit via NFS.

    debug_log "Locating cedana + criu binaries on host..."
    local cedana_bin criu_bin
    cedana_bin="${CEDANA_BIN:-}"
    if [ -z "$cedana_bin" ]; then
        cedana_bin=$(command -v cedana 2>/dev/null) ||
            {
                error_log "cedana binary not found in PATH"
                return 1
            }
    fi
    if [ ! -x "$cedana_bin" ]; then
        error_log "cedana binary not executable at $cedana_bin"
        return 1
    fi
    criu_bin="${CRIU_BIN:-}"
    if [ -z "$criu_bin" ]; then
        criu_bin=$(command -v criu 2>/dev/null) ||
            {
                error_log "criu binary not found in PATH"
                return 1
            }
    fi
    if [ ! -x "$criu_bin" ]; then
        error_log "criu binary not executable at $criu_bin"
        return 1
    fi

    local cedana_slurm_bin="${CEDANA_SLURM_BIN:-/usr/local/bin/cedana-slurm}"
    if [ ! -f "$cedana_slurm_bin" ]; then
        error_log "cedana-slurm binary not found at $cedana_slurm_bin"
        return 1
    fi

    # cedana-slurm-task: spank_cedana.so runs setup.sh's local copy of it on each worker.
    local cedana_task_bin="${CEDANA_TASK_BIN:-/usr/local/bin/cedana-slurm-task}"
    if [ ! -f "$cedana_task_bin" ]; then
        error_log "cedana-slurm-task binary not found at $cedana_task_bin"
        return 1
    fi

    local bins=("$cedana_bin" "$criu_bin" "$cedana_slurm_bin" "$cedana_task_bin")
    if [ "${GPU:-0}" = "1" ]; then
        # `cedana run -g` spawns this; libcedana-gpu.so alone is not enough.
        if [ ! -x /usr/local/bin/cedana-gpu-controller ]; then
            error_log "GPU requested but /usr/local/bin/cedana-gpu-controller is missing (install the gpu plugin)"
            return 1
        fi
        bins+=(/usr/local/bin/cedana-gpu-controller)
    fi

    local libs=()
    local so
    for so in /usr/local/lib/libcedana-*.so \
        /usr/local/lib/spank_cedana.so; do
        [ -f "$so" ] || continue
        # The tracer is not loaded at runtime.
        [[ "$so" == *libcedana-gpu-tracer.so ]] && continue
        libs+=("$so")
    done

    debug_log "Copying ${#bins[@]} binaries and ${#libs[@]} libraries into controller..."
    docker exec "$SLURM_CONTROLLER_CONTAINER" \
        bash -c "rm -rf '$CEDANA_INSTALL_STAGE' && mkdir -p '$CEDANA_INSTALL_STAGE'" || {
        error_log "Failed to prepare install staging directory in $SLURM_CONTROLLER_CONTAINER"
        return 1
    }
    local f
    for f in "${bins[@]}"; do
        _install_into_controller "$f" "/usr/local/bin/$(basename "$f")" 0755 || return 1
    done
    for f in "${libs[@]}"; do
        _install_into_controller "$f" "/usr/local/lib/$(basename "$f")" 0644 || return 1
    done

    debug_log "Waiting for NFS-shared binaries to be visible on compute and login nodes..."
    for c in "${compute_containers[@]}" "${login_containers[@]}"; do
        local waited=0
        local nfs_ok=0
        while [ "$waited" -lt 30 ]; do
            if docker exec "$c" bash -c '
                test -x /usr/local/bin/cedana &&
                test -x /usr/local/bin/cedana-slurm &&
                test -f /usr/local/lib/spank_cedana.so &&
                test -x /usr/local/bin/cedana-slurm-task
            ' 2>/dev/null; then
                nfs_ok=1
                break
            fi
            sleep 1
            waited=$((waited + 1))
        done
        if [ "$nfs_ok" -ne 1 ]; then
            error_log "NFS-shared binaries not visible on $c after ${waited}s"
            docker exec "$c" findmnt -t nfs4 --noheadings 2>/dev/null || true
            docker exec "$c" ls -la /usr/local/bin /usr/local/lib 2>/dev/null || true
            return 1
        fi
        debug_log "  $c: NFS-mounted /usr/local visible (${waited}s)"
    done

    local runtime_plugins="runc"
    local expected_runtime_paths=(
        "/usr/local/bin/criu"
        "/usr/local/lib/libcedana-runc.so"
    )

    debug_log "Installing the SLURM and runtime plugins on controller..."
    docker exec \
        -e CEDANA_PLUGINS_BUILDS="local" \
        -e CEDANA_PLUGINS_LOCAL_SEARCH_PATH="/usr/local/lib:/usr/local/bin" \
        -e CEDANA_PLUGINS_LIB_DIR="/usr/local/lib" \
        -e CEDANA_PLUGINS_BIN_DIR="/usr/local/bin" \
        "$SLURM_CONTROLLER_CONTAINER" bash -c "
            set -euo pipefail
            cedana plugin install slurm ${runtime_plugins}
        " >&"${OUTPUT_FD}" 2>&1 ||
        {
            error_log "Cedana plugin install failed on $SLURM_CONTROLLER_CONTAINER"
            return 1
        }

    # The spoke first: every node's helper connects to it, and fetches its CA from it.
    start_slurm_spoke || return 1

    # As install-release.sh does: config slurm.spoke, then the helper, then setup. The controller runs
    # slurmd too, so it is a worker like the others.
    debug_log "Setting up Cedana on every node (spoke $(slurm_spoke_address))..."
    _make_slurm_storage || return 1
    _setup_cedana_on_node "$SLURM_CONTROLLER_CONTAINER" worker || return 1
    for c in "${compute_containers[@]}"; do
        _setup_cedana_on_node "$c" worker || return 1
    done
    for c in "${login_containers[@]}"; do
        _setup_cedana_on_node "$c" login || return 1
    done

    debug_log "Verifying plugin libraries visible on compute nodes via NFS..."
    for c in "${compute_containers[@]}"; do
        local waited=0
        local plugins_ok=0
        while [ "$waited" -lt 30 ]; do
            if docker exec "$c" bash -c '
                set -euo pipefail
                for path in "$@"; do
                    case "$path" in
                        /usr/local/bin/*) test -x "$path" ;;
                        *) test -f "$path" ;;
                    esac
                done
            ' bash "${expected_runtime_paths[@]}" 2>/dev/null; then
                plugins_ok=1
                break
            fi
            sleep 1
            waited=$((waited + 1))
        done
        if [ "$plugins_ok" -ne 1 ]; then
            error_log "Cedana plugin libs not visible on $c after ${waited}s"
            printf 'Expected runtime paths:\n' >&"${OUTPUT_FD}"
            printf '  %s\n' "${expected_runtime_paths[@]}" >&"${OUTPUT_FD}"
            docker exec "$c" ls -la /usr/local/lib 2>/dev/null || true
            docker exec "$c" ls -la /usr/local/bin/criu 2>/dev/null || true
            return 1
        fi
    done
}

# Prints the file that has the Cedana plugin's line on a node: SLURM's own plugstack.conf, or the one of
# Cedana's that it includes.
slurm_plugstack_file() {
    docker exec "$1" sh -c 'grep -lsE "^[[:space:]]*required[[:space:]].*spank_cedana\.so" /etc/slurm/plugstack.conf /etc/cedana/plugstack*.conf | head -1' | grep .
}

# Checks the plugin on every node, and where jobs are submitted.
_verify_cedana_in_slurm() {
    local c compute_containers=() login_containers=()
    # shellcheck disable=SC2207
    compute_containers=($(_slurm_compute_containers))
    # shellcheck disable=SC2207
    [ "$LOGIN_NODES" -lt 1 ] || login_containers=($(_slurm_login_containers))
    # The engine's config takes 0/1 for slurm.unprivileged; setup writes true/false on the line.
    local want_arg="unprivileged=false"
    case "${CEDANA_SLURM_UNPRIVILEGED:-0}" in 1 | true) want_arg="unprivileged=true" ;; esac
    debug_log "Verifying the Cedana SPANK plugin on compute nodes ($want_arg)..."
    for c in "${compute_containers[@]}"; do
        docker exec -e WANT_ARG="$want_arg" "$c" bash -c '
            set -euo pipefail
            test -f /usr/libexec/cedana/spank_cedana.so || { echo "missing /usr/libexec/cedana/spank_cedana.so"; exit 1; }
            grep -qsE "^[[:space:]]*required[[:space:]]+[^[:space:]]*/spank_cedana\.so[[:space:]]+${WANT_ARG}([[:space:]]|$)" /etc/slurm/plugstack.conf /etc/cedana/plugstack*.conf ||
                { echo "no spank_cedana.so line with ${WANT_ARG} in plugstack.conf"; exit 1; }
            caps=$(getcap /usr/libexec/cedana/cedana-slurm-task 2>/dev/null || true)
            [[ "$caps" == *cap_sys_ptrace* && "$caps" == *cap_checkpoint_restore* ]] ||
                { echo "/usr/libexec/cedana/cedana-slurm-task lacks its capabilities (getcap: $caps)"; exit 1; }
            # The plugin passes both capabilities on as inheritable: the bounding set must hold them
            bnd=$((16#$(awk "/^CapBnd/{print \$2}" /proc/self/status)))
            (( (bnd >> 19) & 1 && (bnd >> 40) & 1 )) ||
                { echo "the bounding set lacks CAP_SYS_PTRACE or CAP_CHECKPOINT_RESTORE"; exit 1; }
        ' >&"${OUTPUT_FD}" 2>&1 ||
            {
                error_log "Cedana plugin check failed on $c"
                docker exec "$c" findmnt -t nfs4 --noheadings 2>/dev/null || true
                docker exec "$c" ls -la /etc/slurm /usr/libexec/cedana 2>/dev/null || true
                return 1
            }
    done
    debug_log "Verifying the Cedana SPANK plugin where jobs are submitted..."
    for c in "${login_containers[@]}" "$(slurm_submission_container)"; do
        docker exec -e WANT_ARG="$want_arg" "$c" bash -c '
            set -euo pipefail
            grep -qsE "^[[:space:]]*required[[:space:]]+[^[:space:]]*/spank_cedana\.so[[:space:]]+${WANT_ARG}([[:space:]]|$)" /etc/slurm/plugstack.conf /etc/cedana/plugstack*.conf ||
                { echo "no spank_cedana.so line with ${WANT_ARG} in plugstack.conf"; exit 1; }
            help=$(sbatch --help 2>&1 || true)
            [[ "$help" == *--cedana-restore-job* ]] || { echo "sbatch --help lists no --cedana options"; exit 1; }
        ' >&"${OUTPUT_FD}" 2>&1 ||
            {
                error_log "Cedana plugin check failed on $c"
                return 1
            }
    done
}

# Sets Cedana up on one node as install-release.sh does, from the binaries and plugins already in
# the shared /usr/local: config slurm.spoke, then the node's helper, which serves the spoke's door,
# then cedana slurm setup (the SPANK plugin, the daemon, and the helper again) through that door.
_setup_cedana_on_node() {
    local c="$1" role="$2"

    docker exec "$c" mkdir -p /etc/cedana
    docker exec \
        -e CEDANA_SLURM_SPOKE="$(slurm_spoke_address)" \
        -e CEDANA_SLURM_UNPRIVILEGED="${CEDANA_SLURM_UNPRIVILEGED:-0}" \
        -e CEDANA_LOG_LEVEL="${CEDANA_LOG_LEVEL:-debug}" \
        -e CEDANA_CRIU_MANAGE_CGROUPS="ignore" \
        -e CEDANA_CHECKPOINT_COMPRESSION="${CEDANA_CHECKPOINT_COMPRESSION:-none}" \
        -e CEDANA_GPU_DEDUP_ENABLED="${CEDANA_GPU_DEDUP_ENABLED:-false}" \
        -e CEDANA_PLUGINS_LIB_DIR="/usr/local/lib" \
        -e CEDANA_PLUGINS_BIN_DIR="/usr/local/bin" \
        "$c" /usr/local/bin/cedana --merge-config version >/dev/null ||
        {
            error_log "cedana --merge-config failed on $c"
            return 1
        }

    docker exec "$c" bash -c '
        set -euo pipefail
        rm -f /run/cedana/door.sock
        /usr/local/bin/cedana-slurm helper install --node-role "$1"
        for _ in $(seq 30); do
            [ -S /run/cedana/door.sock ] && exit 0
            sleep 1
        done
        echo "the helper opened no /run/cedana/door.sock in 30s" >&2
        exit 1
    ' _ "$role" >&"${OUTPUT_FD}" 2>&1 ||
        {
            error_log "The Cedana helper did not start on $c"
            docker exec "$c" tail -30 /var/log/cedana-slurm.log 2>/dev/null || true
            return 1
        }

    docker exec \
        -e CEDANA_PLUGINS_BUILDS="local" \
        -e CEDANA_PLUGINS_LOCAL_SEARCH_PATH="/usr/local/lib:/usr/local/bin" \
        -e CEDANA_PLUGINS_LIB_DIR="/usr/local/lib" \
        -e CEDANA_PLUGINS_BIN_DIR="/usr/local/bin" \
        -e CEDANA_SLURM_NODE_ROLE="$role" \
        "$c" bash -c '
            set -euo pipefail
            cedana slurm setup --node-role "$1"
        ' _ "$role" >&"${OUTPUT_FD}" 2>&1 ||
        {
            error_log "cedana slurm setup --node-role $role failed on $c"
            return 1
        }
}

##############################
# Samples Setup
##############################

# Puts cedana-samples in every node: the run's (/cedana-samples, from the lite image download.yml
# took), else a clone of main.
setup_slurm_samples() {
    # shellcheck disable=SC2207 # container names have no spaces: splitting is intended
    local sample_targets=("$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers) $(_slurm_login_containers))

    if [ -d /cedana-samples/slurm ]; then
        info_log "Copying cedana-samples ($(cat /cedana-samples/.image 2>/dev/null || echo /cedana-samples)) into cluster nodes..."
    else
        info_log "Cloning cedana-samples into cluster nodes..."
    fi

    for c in "${sample_targets[@]}"; do
        if [ -d /cedana-samples/slurm ]; then
            docker exec "$c" bash -c 'rm -rf /data/cedana-samples && mkdir -p /data' &&
                docker cp /cedana-samples "$c:/data/cedana-samples" || {
                error_log "Failed to copy cedana-samples into $c"
                return 1
            }
        else
            docker exec "$c" bash -c '
                apt-get install -y -qq git 2>/dev/null
                rm -rf /data/cedana-samples
                mkdir -p /data
                git clone --depth 1 -b main https://github.com/cedana/cedana-samples.git /data/cedana-samples
            ' || {
                error_log "Failed to clone cedana-samples into $c"
                return 1
            }
        fi

        docker exec "$c" ls -la /data/cedana-samples/ 2>&1 | head -20 >&"${OUTPUT_FD}" || true
    done

    # shellcheck disable=SC2207 # container names have no spaces: splitting is intended
    local exec_targets=("$SLURM_CONTROLLER_CONTAINER" $(_slurm_compute_containers))

    debug_log "Initializing Python virtual environment on execution nodes..."
    # The prebaked node image (cedana-slurm's docker/slurm-node.Dockerfile)
    # has the venv, with these modules, and the build tools.
    for c in "${exec_targets[@]}"; do
        docker exec "$c" bash -c "
            dpkg -s libffi-dev build-essential >/dev/null 2>&1 ||
                apt-get install -y -qq libffi-dev build-essential 2>/dev/null || true
            /data/venv/bin/python -c 'import argon2, bcrypt, passlib, scrypt' 2>/dev/null && exit 0
            python3 -m venv /data/venv
            /data/venv/bin/pip install --upgrade pip
            /data/venv/bin/pip install --quiet argon2-cffi bcrypt passlib scrypt || true
            chmod -R a+rX /data/venv
        "
    done

    debug_log "Patching sbatch files on all nodes..."
    for c in "${sample_targets[@]}"; do
        docker exec "$c" bash -c '
            find /data/cedana-samples/slurm -name "*.sbatch" -type f | while read -r f; do
                awk '\''NR==1 {print; next} !ins && $0 !~ /^[[:space:]]*#/ && $0 !~ /^[[:space:]]*$/ {print "source /data/venv/bin/activate"; ins=1} {print}'\'' "$f" > "$f.tmp" && mv "$f.tmp" "$f"
            done
        '
    done

    info_log "cedana-samples ready in all cluster nodes"
}

setup_slurm_unprivileged_user() {
    local user="${SLURM_SUBMIT_USER:-cedana}"
    local uid="${SLURM_SUBMIT_UID:-2000}"
    # shellcheck disable=SC2207 # container names have no spaces: splitting is intended
    local all_nodes=("$SLURM_CONTROLLER_CONTAINER" "$(slurm_submission_container)" $(_slurm_compute_containers) $(_slurm_login_containers))

    info_log "Creating unprivileged submit user '$user' (uid $uid) on cluster nodes..."

    for c in "${all_nodes[@]}"; do
        docker exec "$c" bash -c "
            id '$user' &>/dev/null || useradd -m -u '$uid' -U -s /bin/bash '$user'
            chmod -R a+rwX /data/cedana-samples /data/venv 2>/dev/null || true # samples install what they need
        " || {
            error_log "Failed to create submit user '$user' in $c"
            return 1
        }
    done

    slurm_exec sacctmgr -i add user "$user" Account=default 2>/dev/null || true

    debug_log "Unprivileged submit user '$user' ready"
}
