#!/usr/bin/env bats

# bats file_tags=slurm,installer

# cedana-slurm's scripts/install-release.sh as an operator runs it, on a cluster without Cedana: from
# Cedana Cloud, once, on the controller, which sets up the other nodes through SLURM, then on the login
# node with the command that prints. Then what they would do next: run a job, checkpoint and restore
# it, upgrade, and uninstall. The other suites set Cedana up from the run's artifacts instead.
#
# SLURM_INSTALL_VERSIONS names what is installed, as the script's own environment does (e.g.
# "VERSION=main CEDANA_VERSION=main ..."). The tests go in order, each on what the one before left.

load ../helpers/utils
load ../helpers/slurm
load ../helpers/cloud

load_lib support
load_lib assert

SAMPLE=cpu/counting.sbatch

# The installer runs the spoke on the controller
slurm_spoke_container() { echo "$SLURM_CONTROLLER_CONTAINER"; }

nodes() {
    echo "$SLURM_CONTROLLER_CONTAINER"
    _slurm_compute_containers
}

# Runs the installer on the controller, as piped from Cedana Cloud, with more settings in ENVS
#   installer [argument...]
installer() {
    local env=()
    read -r -a env <<<"$SLURM_INSTALL_VERSIONS ${ENVS:-}"
    docker exec -i "$SLURM_CONTROLLER_CONTAINER" env "${env[@]}" bash -s -- "$@" <"$BATS_FILE_TMPDIR/install.sh"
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
    local version
    version="$(tr ' ' '\n' <<<"$SLURM_INSTALL_VERSIONS" | sed -n 's/^VERSION=//p')"
    curl -fsSL --retry 5 --retry-all-errors "$CEDANA_CLOUD_URL/install/slurm?version=$version&build=alpha" -o "$BATS_FILE_TMPDIR/install.sh"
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

@test "installer: a SLURM version without a build is refused, and nothing is changed" {
    ENVS="CEDANA_SLURM_BUILDS=amd64/slurm-1-2-3-1 CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN" run installer
    assert_failure
    assert_output --partial "is not supported"
    assert_output --partial "It supports SLURM 1.2.3 on x86_64."
    run docker exec "$SLURM_CONTROLLER_CONTAINER" ls -d /etc/cedana /usr/local/bin/cedana /etc/systemd/system/cedana-spoke.service
    refute_output --regexp '^/'
}

@test "installer: one command sets up the cluster, and the one it prints a login node" {
    local c command
    ENVS="CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN CEDANA_STORAGE=$SLURM_INSTALL_STORAGE CEDANA_CLUSTER_NAME=$SLURM_INSTALL_NAME" run installer
    assert_success
    assert_output --partial "Cedana runs on $(nodes | wc -w) of $(nodes | wc -w) nodes"
    command="$(grep -o 'curl .*/slurm/install' <<<"$output")"
    [ -n "$command" ]
    for c in $(_slurm_login_containers); do
        run docker exec "$c" bash -c "set -o pipefail; $command | bash"
        assert_success
    done
    wait_for_slurm_helpers

    # Only the spoke's node has a token of the organization's
    for c in $(_slurm_compute_containers) $(_slurm_login_containers); do
        docker exec "$c" systemctl is-active cedana-slurm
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
@test "installer: run again, it upgrades without a token, and a running job goes on and can be checkpointed" {
    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/$SAMPLE")
    wait_for_slurm_job_state "$job" RUNNING 90

    run installer
    assert_success
    assert_output --partial "Cedana runs on $(nodes | wc -w) of $(nodes | wc -w) nodes"
    # What the first run was told is kept
    docker exec "$SLURM_CONTROLLER_CONTAINER" grep -q -- "--storage=$SLURM_INSTALL_STORAGE " /etc/systemd/system/cedana-spoke.service
    wait_for_slurm_helpers

    wait_for_slurm_job_state "$job" RUNNING 5
    wait_for_slurm_job_progress "$job" 60
    [ "$(slurm_exec scontrol show job "$job" | grep -oP 'Restarts=\K\d+')" = 0 ]

    # Its monitor registers with the new helper
    wait_for_slurm_operation "$(checkpoint_slurm_job "$job" 120)" 180

    # Nor is Cedana removed from under it
    run installer --uninstall
    assert_failure
    assert_output --partial "Job $job runs under Cedana"
    assert_output --partial "Nothing was removed."
}

@test "installer: uninstalling leaves SLURM as it was" {
    local c
    # The last test's job is gone, from the spoke's list too, which is up to a second old
    until [ -z "$(slurm_exec squeue -h)" ]; do sleep 1; done
    sleep 2
    for c in $(_slurm_login_containers); do
        run docker exec "$c" cedana slurm destroy
        assert_success
    done
    run installer --uninstall
    assert_success
    for c in $(nodes) $(_slurm_login_containers); do
        run docker exec "$c" bash -c 'ls -d /etc/cedana /usr/local/bin/*cedana* /usr/local/bin/criu /usr/local/lib/*cedana* /usr/local/sbin/cedana-spoke \
            /etc/systemd/system/cedana* 2>/dev/null; grep -s spank_cedana /etc/slurm/plugstack.conf; pgrep -ax "cedana|cedana-slurm|cedana-spoke"'
        assert_output ""
    done

    # A job without Cedana, as before it was there
    job=$(slurm_submit_exec sbatch --parsable --output=/dev/null --wrap 'sleep 300')
    wait_for_slurm_job_state "$job" RUNNING 90
}
