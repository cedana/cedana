#!/usr/bin/env bats

# bats file_tags=slurm,unprivileged,cloud

# Checkpoints in Cedana Cloud's storage (cedana://): the spoke enrolls, and gives each job's user
# signed URLs for the files of a checkpoint they may restore, and for nothing else.

load ../helpers/utils
load ../helpers/slurm
load ../helpers/cloud

SAMPLE=cpu/counting.sbatch
SECOND_USER=mallory

setup_file() {
    [ -n "${CEDANA_CLOUD_CLIENT_ID:-}" ] || return 0
    cloud_forget_stale
    CEDANA_CLOUD_ENROLLMENT_TOKEN="$(cloud_enrollment_token)"
    export CEDANA_CLOUD_ENROLLMENT_TOKEN LOCAL_STORAGE="$SLURM_SPOKE_STORAGE"
    move_slurm_storage "cedana://ci/test-slurm-$(unix_nano)"
}

teardown_file() {
    [ -n "${CEDANA_CLOUD_CLIENT_ID:-}" ] || return 0
    move_slurm_storage "$LOCAL_STORAGE" # as the other tests expect it
}

setup() {
    [ -n "${CEDANA_CLOUD_CLIENT_ID:-}" ] || skip "needs Cedana Cloud (CEDANA_CLOUD_CLIENT_ID)"
    [ -n "${SLURM_SUBMIT_USER:-}" ] || skip "needs a non-root submit user (SLURM_SUBMIT_USER)"
}

teardown() {
    [ -z "${away:-}" ] || docker exec "$(slurm_spoke_container)" systemctl start cedana-spoke
    cancel_slurm_job "${job:-}"
}

# Asks the spoke's door for a file as a user, signed in with MUNGE, and prints the HTTP code.
#   user_file <user> <method> <path after /v1/storage/files> [json body]
user_file() {
    # shellcheck disable=SC2016 # expanded by the node's shell
    docker exec -u "$1" -e METHOD="$2" -e REST="$3" -e BODY="${4:-}" -e CA="$SLURM_SPOKE_CA" "$(slurm_spoke_container)" bash -c '
        token="$(curl -sSf -X POST --cacert "$CA" -H "Authorization: Bearer $(munge -s cedana-spoke)" https://localhost:8090/slurm/session | jq -er .token)" &&
            curl -sS -o /dev/null -w "%{http_code}" -X "$METHOD" --cacert "$CA" -H "Authorization: Bearer $token" \
                -H "Content-Type: application/json" ${BODY:+-d "$BODY"} "https://localhost:8443/v1/storage/files$REST"'
}

# bats test_tags=dump,restore,samples
@test "cedana://: a job is checkpointed and restored" {
    test_slurm_job SUBMIT_DUMP_RESTORE "$SLURM_SAMPLES_DIR/$SAMPLE" 15
}

# bats test_tags=dump,restore,fallback
@test "cedana://: a checkpoint whose file is gone starts the job fresh, and says so" {
    SLURM_RESTORE_EXPECT=fallback test_slurm_job SUBMIT_DUMP_RESTORE "$SLURM_SAMPLES_DIR/$SAMPLE" 15

    # The wrapper passes on why the spoke gave the engine no file
    slurm_spoke_api GET "/operations?kind=OPERATION_KIND_RESTORE" | jq -r '.operations[0].message' | grep "the spoke answered 404"
}

# bats test_tags=dump
@test "cedana://: a user gets the files of their own checkpoint, and no others" {
    SLURM_SUBMIT_USER="$SECOND_USER" SLURM_SUBMIT_UID=2099 setup_slurm_unprivileged_user

    # Not local, so teardown can cancel it.
    job=$(slurm_submit_job "$SLURM_SAMPLES_DIR/$SAMPLE")
    wait_for_slurm_job_state "$job" RUNNING 90
    local op id file dir
    op=$(checkpoint_slurm_job "$job")
    wait_for_slurm_operation "$op" 180
    id=$(slurm_operation "$op" | jq -er .checkpointId)
    file=$(slurm_checkpoint_path "$id")
    file="${file#cedana://}"
    dir="$(dirname "$file")"

    [ "$(user_file "$SLURM_SUBMIT_USER" POST :download "{\"path\": \"$file\"}")" = 200 ]
    [ "$(user_file "$SECOND_USER" POST :download "{\"path\": \"$file\"}")" = 403 ]
    [ "$(user_file "$SECOND_USER" POST :download "{\"path\": \"$file.manifest.json\"}")" = 403 ]
    # Its owner no more than its restore needs
    [ "$(user_file "$SLURM_SUBMIT_USER" POST :upload "{\"path\": \"$file\"}")" = 403 ]
    [ "$(user_file "$SLURM_SUBMIT_USER" POST :delete "{\"path\": \"$file\"}")" = 403 ]
    [ "$(user_file "$SLURM_SUBMIT_USER" POST :download "{\"path\": \"$file/../other.tar\"}")" = 403 ]
    [ "$(user_file "$SLURM_SUBMIT_USER" GET "?path=$dir")" = 403 ]
}

# bats test_tags=dump,restore
@test "cedana://: a requeued job waits for a spoke that is away, and goes on from its checkpoint" {
    printf '#!/bin/bash\nbash cpu_smr/counting.sh\n' >"$BATS_TEST_TMPDIR/count.sh" # its errors go to its output
    job=$(slurm_submit_script "$BATS_TEST_TMPDIR/count.sh")
    wait_for_slurm_job_state "$job" RUNNING 90
    wait_for_slurm_operation "$(checkpoint_slurm_job "$job")" 180

    away=1
    docker exec "$(slurm_spoke_container)" systemctl stop cedana-spoke
    slurm_exec scontrol requeue "$job"
    local deadline=$((SECONDS + 300))
    until _job_output_has "$job" "waiting for Cedana's spoke"; do [ "$SECONDS" -lt "$deadline" ]; done
    docker exec "$(slurm_spoke_container)" systemctl start cedana-spoke
    away=""
    _wait_monitor_logged "$job" 120 "attempt started" attempt=1 start=restore
    wait_for_slurm_job_state "$job" RUNNING 60
}
