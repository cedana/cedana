#!/usr/bin/env bats

# bats file_tags=slurm,installer

# What only cedana-slurm's installer does: what it refuses, each step of an install, an upgrade while a job
# runs, and an uninstall. That what it installs works is tested by every suite, on clusters it set up
# (SLURM_INSTALL, see helpers/slurm_setup.bash).
#
# This one starts from SLURM_INSTALL=none. The tests go in order, each on what the one before left.

load ../helpers/utils
load ../helpers/slurm
load ../helpers/cloud

load_lib support
load_lib assert

SAMPLE=cpu/counting.sbatch

# SLURM's nodes: the controller runs slurmd too
nodes() {
    echo "$SLURM_CONTROLLER_CONTAINER"
    _slurm_compute_containers
}

installer() { slurm_installer "$1" "${ENVS:-}" "${@:2}"; }

setup_file() {
    [ "$SLURM_INSTALL" = none ] || return 0
    export SLURM_INSTALL_NAME SLURM_INSTALL_STORAGE
    SLURM_INSTALL_NAME="test-slurm-$(unix_nano)"
    SLURM_INSTALL_STORAGE="${SLURM_INSTALL_STORAGE:-cedana://ci/$SLURM_INSTALL_NAME}"
    SLURM_SPOKE_STORAGE="$SLURM_INSTALL_STORAGE" _make_slurm_storage
    if [ -z "${CEDANA_CLOUD_ENROLLMENT_TOKEN:-}" ]; then
        CEDANA_CLOUD_ENROLLMENT_TOKEN="$(cloud_enrollment_token)"
        export CEDANA_CLOUD_ENROLLMENT_TOKEN
    fi
}

teardown_file() {
    [ "$SLURM_INSTALL" = none ] || return 0
    # Gone already if the uninstall worked
    local id
    id="$(docker exec "$(slurm_spoke_container)" cat /var/lib/cedana-spoke/cluster-id 2>/dev/null)" && cloud_deregister "$id" || true
}

setup() {
    [ "$SLURM_INSTALL" = none ] || skip "needs a cluster without Cedana (SLURM_INSTALL=none)"
}

teardown() {
    cancel_slurm_job "${job:-}"
}

@test "installer: a SLURM version without a build is refused, and nothing is changed" {
    ENVS="CEDANA_SLURM_BUILDS=amd64/slurm-1-2-3-1 CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN" run installer "$(slurm_spoke_container)"
    assert_failure
    assert_output --partial "is not supported"
    assert_output --partial "It supports SLURM 1.2.3 on x86_64."
    run docker exec "$(slurm_spoke_container)" ls -d /etc/cedana /usr/local/bin/cedana /etc/systemd/system/cedana-spoke.service
    refute_output --regexp '^/'
}

@test "installer: a node at a time, the spoke's first" {
    local one others spoke
    spoke="$(slurm_spoke_container)"
    one="$(_slurm_compute_containers | awk '{ print $1 }')"
    others="$(nodes | wc -w)"
    run installer "$one" --spoke "$spoke"
    assert_failure
    assert_output --partial "The spoke on $spoke doesn't answer"

    ENVS="CEDANA_ENROLLMENT_TOKEN=$CEDANA_CLOUD_ENROLLMENT_TOKEN CEDANA_CHECKPOINT_DIR=$SLURM_INSTALL_STORAGE CEDANA_CLUSTER_NAME=$SLURM_INSTALL_NAME" run installer "$spoke"
    assert_success
    assert_output --partial "Cedana doesn't run yet on $others of SLURM's $others other nodes"
    assert_output --partial "sudo bash -s -- --spoke $spoke"
    # A machine without Cedana still runs jobs
    slurm_submit_exec srun -w "$one" true

    if [[ "$SLURM_INSTALL_STORAGE" == /* ]]; then
        # Without the cluster's directory nothing is changed; with one it can't write in, it says so
        docker exec "$one" mv "$SLURM_INSTALL_STORAGE" "$SLURM_INSTALL_STORAGE.away"
        run installer "$one" --spoke "$spoke"
        assert_failure
        assert_output --partial "it has no directory $SLURM_INSTALL_STORAGE"
        assert_output --partial "Nothing was changed."
        docker exec "$one" bash -c 'mv "$0.away" "$0" && mount --bind "$0" "$0" && mount -o remount,ro,bind "$0"' "$SLURM_INSTALL_STORAGE"
        run installer "$one" --spoke "$spoke"
        docker exec "$one" umount "$SLURM_INSTALL_STORAGE"
        assert_failure
        assert_output --partial "$one: doesn't work yet: storage write"
        assert_output --partial "read-only file system"
    fi
    run installer "$one" --spoke "$spoke"
    assert_success
    assert_output --partial "$one: reaches the spoke and the checkpoint storage"
    slurm_submit_exec sbatch --help 2>&1 | grep -- --cedana-restore-job
}

@test "installer: all nodes at once, from the spoke's" {
    local c
    run installer "$(slurm_spoke_container)" --all-nodes
    assert_success
    assert_output --partial "Cedana runs on this node and $(nodes | wc -w) of SLURM's $(nodes | wc -w) other nodes"
    assert_output --partial ": reaches the spoke and the checkpoint storage"
    # Each node of the test's has a directory of its own
    [[ "$SLURM_INSTALL_STORAGE" != /* ]] || assert_output --partial "restores only on those that share its directory"
    wait_for_slurm_helpers

    # Only the spoke's node has a token of the organization's
    for c in $(nodes); do
        docker exec "$c" systemctl is-active cedana-slurm
        run docker exec "$c" grep -rl "$CEDANA_CLOUD_ENROLLMENT_TOKEN" /etc/cedana /etc/systemd/system
        assert_failure
        assert_output ""
    done
}

# bats test_tags=dump
@test "installer: run again, it upgrades without a token, and a running job goes on and can be checkpointed" {
    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/$SAMPLE")
    wait_for_slurm_job_state "$job" RUNNING 90

    local host c
    host="$(_get_batch_host "$job")"
    for c in "$(slurm_spoke_container)" "$host"; do
        run installer "$c"
        assert_success
    done
    # What the first run was told is kept
    docker exec "$(slurm_spoke_container)" grep -q -- "--checkpoint-dir=$SLURM_INSTALL_STORAGE " /etc/systemd/system/cedana-spoke.service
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
    run installer "$(slurm_spoke_container)" --uninstall --all-nodes
    assert_failure
    assert_output --partial "Job $job runs under Cedana"
}

@test "installer: uninstalling leaves SLURM as it was" {
    local c
    # The last test's job is gone, from the spoke's list too, which is up to a second old
    until [ -z "$(slurm_exec squeue -h)" ]; do sleep 1; done
    sleep 2
    # Not the spoke alone, while nodes use it
    run installer "$(slurm_spoke_container)" --uninstall
    assert_failure
    assert_output --partial "without the spoke on this node"
    run installer "$(slurm_spoke_container)" --uninstall --all-nodes
    assert_success
    for c in $(nodes) $(_slurm_login_containers); do
        run slurm_cedana_left "$c"
        assert_output ""
    done

    # A job without Cedana, as before it was there
    job=$(slurm_submit_exec sbatch --parsable --output=/dev/null --wrap 'sleep 300')
    wait_for_slurm_job_state "$job" RUNNING 90
}
