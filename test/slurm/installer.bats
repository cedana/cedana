#!/usr/bin/env bats

# bats file_tags=slurm,installer

# cedana-slurm's scripts/install-release.sh as an operator runs it, on a cluster without Cedana: from
# Cedana Cloud, on the controller, then on another node and the login node, then on the controller for
# every node at once. Then what they would do next: run a job, checkpoint and restore it, upgrade, and
# uninstall. The other suites set Cedana up from the run's artifacts instead.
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

# Runs the installer on a node, as piped from Cedana Cloud, with more settings in ENVS
#   installer <container> [argument...]
installer() {
    local c="$1" env=()
    shift
    read -r -a env <<<"$SLURM_INSTALL_VERSIONS ${ENVS:-}"
    docker exec -i "$c" env "${env[@]}" bash -s -- "$@" <"$BATS_FILE_TMPDIR/install.sh"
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
    ENVS="CEDANA_SLURM_BUILDS=amd64/slurm-1-2-3-1 CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN" run installer "$SLURM_CONTROLLER_CONTAINER"
    assert_failure
    assert_output --partial "is not supported"
    assert_output --partial "It supports SLURM 1.2.3 on x86_64."
    run docker exec "$SLURM_CONTROLLER_CONTAINER" ls -d /etc/cedana /usr/local/bin/cedana /etc/systemd/system/cedana-spoke.service
    refute_output --regexp '^/'
}

@test "installer: a node at a time, the controller first" {
    local c one others
    one="$(_slurm_compute_containers | awk '{ print $1 }')"
    others="$(_slurm_compute_containers | wc -w)"
    run installer "$one" --spoke "$SLURM_CONTROLLER_CONTAINER"
    assert_failure
    assert_output --partial "The spoke on $SLURM_CONTROLLER_CONTAINER doesn't answer"

    ENVS="CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN CEDANA_CHECKPOINT_DIR=$SLURM_INSTALL_STORAGE CEDANA_CLUSTER_NAME=$SLURM_INSTALL_NAME" run installer "$SLURM_CONTROLLER_CONTAINER"
    assert_success
    assert_output --partial "Cedana doesn't run yet on $others of SLURM's $others other nodes"
    assert_output --partial "sudo bash -s -- --spoke $SLURM_CONTROLLER_CONTAINER"
    # A machine without Cedana still submits and runs jobs
    slurm_submit_exec sbatch --help >/dev/null
    slurm_submit_exec srun -w "$one" true

    for c in "$one" $(_slurm_login_containers); do
        run installer "$c" --spoke "$SLURM_CONTROLLER_CONTAINER"
        assert_success
    done
    slurm_submit_exec sbatch --help 2>&1 | grep -- --cedana-restore-job
}

@test "installer: all nodes at once, from the controller" {
    local c
    run installer "$SLURM_CONTROLLER_CONTAINER" --all-nodes
    assert_success
    assert_output --partial "Cedana runs on $(nodes | wc -w) of $(nodes | wc -w) nodes"
    wait_for_slurm_helpers

    # Only the spoke's node has a token of the organization's
    for c in $(_slurm_compute_containers) $(_slurm_login_containers); do
        docker exec "$c" systemctl is-active cedana-slurm
        run docker exec "$c" grep -rl "$CEDANA_CLOUD_ENROLLMENT_TOKEN" /etc/cedana /etc/systemd/system
        assert_failure
        assert_output ""
    done
}

# bats test_tags=dump,restore
@test "installer: a job is checkpointed and restored" {
    test_slurm_job SUBMIT_DUMP_RESTORE "$SLURM_SAMPLES_DIR/$SAMPLE" 15
}

# bats test_tags=dump
@test "installer: run again, it upgrades without a token, and a running job goes on and can be checkpointed" {
    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/$SAMPLE")
    wait_for_slurm_job_state "$job" RUNNING 90

    local host c
    host="$(_get_batch_host "$job")"
    for c in "$SLURM_CONTROLLER_CONTAINER" "$host"; do
        run installer "$c"
        assert_success
    done
    # What the first run was told is kept
    docker exec "$SLURM_CONTROLLER_CONTAINER" grep -q -- "--checkpoint-dir=$SLURM_INSTALL_STORAGE " /etc/systemd/system/cedana-spoke.service
    wait_for_slurm_helpers

    wait_for_slurm_job_state "$job" RUNNING 5
    wait_for_slurm_job_progress "$job" 60
    [ "$(slurm_exec scontrol show job "$job" | grep -oP 'Restarts=\K\d+')" = 0 ]

    # Its monitor registers with the new helper
    wait_for_slurm_operation "$(checkpoint_slurm_job "$job" 120)" 180

    # Nor is Cedana removed from under it
    run installer "$host" --uninstall
    assert_failure
    assert_output --partial "Job $job runs under Cedana"
    run installer "$SLURM_CONTROLLER_CONTAINER" --uninstall --all-nodes
    assert_failure
    assert_output --partial "Job $job runs under Cedana"
}

@test "installer: uninstalling leaves SLURM as it was" {
    local c
    # The last test's job is gone, from the spoke's list too, which is up to a second old
    until [ -z "$(slurm_exec squeue -h)" ]; do sleep 1; done
    sleep 2
    for c in $(_slurm_login_containers); do
        run installer "$c" --uninstall
        assert_success
    done
    # Not the spoke alone, while nodes use it
    run installer "$SLURM_CONTROLLER_CONTAINER" --uninstall
    assert_failure
    assert_output --partial "without the spoke on this node"
    run installer "$SLURM_CONTROLLER_CONTAINER" --uninstall --all-nodes
    assert_success
    for c in $(nodes) $(_slurm_login_containers); do
        run docker exec "$c" bash -c 'ls -d /etc/cedana /usr/local/bin/*cedana* /usr/local/bin/criu /usr/local/lib/*cedana* /usr/local/sbin/cedana-spoke \
            /etc/systemd/system/cedana* 2>/dev/null; grep -s cedana /etc/slurm/plugstack.conf; pgrep -ax "cedana|cedana-slurm|cedana-spoke"'
        assert_output ""
    done

    # A job without Cedana, as before it was there
    job=$(slurm_submit_exec sbatch --parsable --output=/dev/null --wrap 'sleep 300')
    wait_for_slurm_job_state "$job" RUNNING 90
}
