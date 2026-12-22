#!/usr/bin/env bats

# bats file_tags=slurm,installer

# cedana-slurm's scripts/install-release.sh as an operator runs it, on a cluster without Cedana: from
# Cedana Cloud's registry, the spoke's node first and each other node through it. Then what they
# would do next: run a job, checkpoint and restore it, install again, and uninstall. The other
# suites set Cedana up from the run's artifacts instead.
#
# SLURM_INSTALL_VERSIONS names what is installed, as the script's own environment does (e.g.
# "VERSION=main CEDANA_VERSION=main ..."). The tests go in order, each on what the one before left.

load ../helpers/utils
load ../helpers/slurm
load ../helpers/cloud

load_lib support
load_lib assert

SAMPLE=cpu/counting.sbatch
INSTALLER=/root/install-release.sh

# Every node, the spoke's first and the controller last, with its role
nodes() {
    local c
    for c in $(_slurm_compute_containers); do echo "$c worker"; done
    for c in $(_slurm_login_containers); do echo "$c login"; done
    echo "$SLURM_CONTROLLER_CONTAINER controller"
}

# Runs the installer on a node, with the enrollment token only on the spoke's
#   install <container> <role>
install() {
    local c="$1" role="$2" spoke args=() env=()
    spoke="$(slurm_spoke_container)"
    read -r -a env <<<"$SLURM_INSTALL_VERSIONS"
    env+=("CEDANA_CLOUD_URL=$CEDANA_CLOUD_URL" "CEDANA_STORAGE=$SLURM_INSTALL_STORAGE" "CEDANA_CLUSTER_NAME=$SLURM_INSTALL_NAME")
    if [ "$c" = "$spoke" ]; then
        args+=(--run-spoke)
        env+=("CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN")
    fi
    info_log "Installing Cedana on $c ($role)..."
    printf '%s\n' "${env[@]}" | docker exec -i "$c" bash -c 'umask 077 && cat >/root/cedana.env'
    docker cp -q "$BATS_FILE_TMPDIR/install-release.sh" "$c:$INSTALLER"
    docker exec "$c" bash -c 'set -a; . /root/cedana.env; set +a; exec bash "$0" "$@"' "$INSTALLER" \
        --spoke "$spoke" --node-role "$role" "${args[@]}"
}

setup_file() {
    [ -n "${SLURM_INSTALL_VERSIONS:-}" ] || return 0
    export SLURM_INSTALL_NAME SLURM_INSTALL_STORAGE
    SLURM_INSTALL_NAME="test-slurm-$(unix_nano)"
    SLURM_INSTALL_STORAGE="${SLURM_INSTALL_STORAGE:-cedana://ci/$SLURM_INSTALL_NAME}"
    if [ -z "${CEDANA_CLOUD_ENROLLMENT_TOKEN:-}" ]; then
        CEDANA_CLOUD_ENROLLMENT_TOKEN="$(cloud_enrollment_token)"
        export CEDANA_CLOUD_ENROLLMENT_TOKEN
    fi
    # As the UI has an operator fetch it
    local version
    version="$(tr ' ' '\n' <<<"$SLURM_INSTALL_VERSIONS" | sed -n 's/^VERSION=//p')"
    curl -fsSL --retry 5 --retry-all-errors -G -H "Authorization: Bearer $CEDANA_CLOUD_ENROLLMENT_TOKEN" \
        --data-urlencode "version=$version" -d arch=amd64 -d build=alpha -d repository=cedana-slurm \
        "$CEDANA_CLOUD_URL/v1/registry/binaries/install-release.sh/file" -o "$BATS_FILE_TMPDIR/install-release.sh"
}

teardown_file() {
    [ -n "${SLURM_INSTALL_VERSIONS:-}" ] || return 0
    # Gone already if the uninstall worked
    local id
    id="$(docker exec "$(slurm_spoke_container)" cat /var/lib/cedana-spoke/cluster-id 2>/dev/null)" && cloud_deregister "$id" || true
}

setup() {
    [ -n "${SLURM_INSTALL_VERSIONS:-}" ] || skip "needs the versions to install (SLURM_INSTALL_VERSIONS)"
}

teardown() {
    cancel_slurm_job "${job:-}"
}

@test "installer: every node installs, through the spoke" {
    local c role
    while read -r c role; do
        run install "$c" "$role"
        assert_success
        docker exec "$c" systemctl is-active cedana-slurm
    done < <(nodes)
    wait_for_slurm_helpers

    # No node but the spoke's has a token of the organization's
    for c in $(nodes | awk 'NR > 1 { print $1 }'); do
        run docker exec "$c" grep -rl "$CEDANA_CLOUD_ENROLLMENT_TOKEN" /etc/cedana /etc/systemd/system
        assert_failure
        assert_output ""
    done
    slurm_submit_exec sbatch --help 2>&1 | grep -- --cedana-restore-job
}

# bats test_tags=dump,restore
@test "installer: a job is checkpointed and restored" {
    test_slurm_job SUBMIT_DUMP_RESTORE "$SLURM_SAMPLES_DIR/$SAMPLE" 15
}

# bats test_tags=dump
@test "installer: installing again leaves a running job running, and it can still be checkpointed" {
    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/$SAMPLE")
    wait_for_slurm_job_state "$job" RUNNING 90
    local host role
    host="$(_get_batch_host "$job")"

    run install "$host" worker
    assert_success
    wait_for_slurm_helpers

    wait_for_slurm_job_state "$job" RUNNING 5
    wait_for_slurm_job_progress "$job" 60
    [ "$(slurm_exec scontrol show job "$job" | grep -oP 'Restarts=\K\d+')" = 0 ]

    # Its monitor registers with the new helper
    wait_for_slurm_operation "$(checkpoint_slurm_job "$job" 120)" 180
}

@test "installer: uninstalling leaves SLURM as it was" {
    local c role
    # The spoke's node last: the others are served by it until they go
    while read -r c role; do
        run docker exec "$c" cedana slurm destroy
        assert_success
        run docker exec "$c" bash -c 'ls -d /etc/cedana /usr/local/bin/*cedana* /usr/local/bin/criu /usr/local/lib/*cedana* /usr/local/sbin/cedana-spoke \
            /etc/systemd/system/cedana* 2>/dev/null; grep -s spank_cedana /etc/slurm/plugstack.conf; pgrep -ax "cedana|cedana-slurm|cedana-spoke"'
        assert_output ""
    done < <(nodes | tac)

    # A job without Cedana, as before it was there
    job=$(slurm_submit_exec sbatch --parsable --output=/dev/null --wrap 'sleep 300')
    wait_for_slurm_job_state "$job" RUNNING 90
}
