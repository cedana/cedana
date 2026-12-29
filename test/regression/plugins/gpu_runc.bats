#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
#
# bats file_tags=gpu,runc

load ../../helpers/utils
load ../../helpers/daemon
load ../../helpers/runc
load ../../helpers/gpu

load_lib support
load_lib assert
load_lib file

export CEDANA_CHECKPOINT_COMPRESSION=gzip # To avoid blowing up storage budget

setup_file() {
    trap_gpu_signals
    if ! cmd_exists nvidia-smi; then
        skip "GPU not available"
    fi
    setup_file_daemon
    do_once setup_rootfs_cuda
}

setup() {
    trap_gpu_signals
    setup_daemon
}

teardown() {
    teardown_daemon
    check_rootfs_cuda_mounts
    check_gpu_signals
}

teardown_file() {
    teardown_file_daemon
    check_gpu_signals
}

###########
### Run ###
###########

@test "[$GPU_INFO] run GPU container (non-GPU binary)" {
    jid=$(unix_nano)
    bundle="$(create_cmd_bundle_cuda "echo hello")"

    debug cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled --attach
}

@test "[$GPU_INFO] run GPU container (GPU binary)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/mem-throughput-saxpy")"

    debug cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled --attach
}

# bats test_tags=serverless
@test "[$GPU_INFO] run GPU container (GPU binary, without daemon)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/mem-throughput-saxpy")"

    debug cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled --no-server
}

############
### Dump ###
############

# bats test_tags=dump
@test "[$GPU_INFO] dump GPU container (non-GPU binary)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle_cuda "date-loop.sh")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    run cedana job kill "$jid"
}

# bats test_tags=dump
@test "[$GPU_INFO] dump GPU container (vector add)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/vector_add")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    run cedana job kill "$jid"
}

# bats test_tags=dump,hostmem
@test "[$GPU_INFO] dump GPU container (vector add hostmem)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/vector_add_host")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    run cedana job kill "$jid"
}


# bats test_tags=dump
@test "[$GPU_INFO] dump GPU container (mem throughput saxpy)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/mem-throughput-saxpy-loop")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    run cedana job kill "$jid"
}

###############
### Restore ###
###############

# bats test_tags=restore
@test "[$GPU_INFO] restore GPU container (non-GPU binary)" {
    jid=$(unix_nano)
    bundle="$(create_workload_bundle_cuda "date-loop.sh")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    run cedana job delete "$jid"
}

# bats test_tags=restore
@test "[$GPU_INFO] restore GPU container (vector add)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/vector_add")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    run cedana job delete "$jid"
}

# bats test_tags=restore,hostmem
@test "[$GPU_INFO] restore GPU container (vector add hostmem)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/vector_add_host")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    run cedana job delete "$jid"
}

# bats test_tags=restore,crcr,hostmem
@test "[$GPU_INFO] restore->dump->restore GPU container (vector add hostmem)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/vector_add_host")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    run cedana job delete "$jid"
}

# bats test_tags=restore
@test "[$GPU_INFO] restore GPU container (mem throughput saxpy)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/mem-throughput-saxpy-loop")"

    cedana run runc --bundle "$bundle" --jid "$jid" --gpu-enabled
    watch_logs "$jid"

    sleep 1

    cedana dump job "$jid"

    cedana restore job "$jid"
    watch_logs "$jid"

    sleep 1

    run bats_pipe cedana ps \| grep "$jid"
    assert_success
    refute_output --partial "halted"

    run cedana job kill "$jid"
    run cedana job delete "$jid"
}

# bats test_tags=restore,serverless
@test "[$GPU_INFO] restore GPU container (mem throughput saxpy, without daemon)" {
    jid=$(unix_nano)
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/mem-throughput-saxpy-loop")"

    debug cedana run runc --bundle "$bundle" --gpu-enabled --no-server --detach "$jid" > /dev/null 2>&1 < /dev/null

    sleep 1

    run cedana dump runc "$jid"
    assert_success
    dump_file=$(echo "$output" | tail -n 1 | awk '{print $NF}')
    assert_exists "$dump_file"

    runc delete "$jid"

    debug cedana restore runc --path "$dump_file" --id "$jid" --bundle "$bundle" --detach --no-server

    wait_for_container_status "$jid" "running"
    run runc kill "$jid" KILL
    wait_for_container_status "$jid" "stopped"
    run runc delete "$jid"
}

# With the plugins in directories of its own, as another build of the GPU plugin is installed while
# the container runs, and other tests run with the installed one
# bats test_tags=dump,restore,serverless
@test "[$GPU_INFO] restore GPU container started before another build of the plugin was installed" {
    local id dir log bundle value pid
    id=$(unix_nano)
    dir=$(mktemp -d)
    log="$dir/log"
    bundle="$(create_samples_workload_bundle_cuda "gpu_smr/cuda_graph_loop")" # checks its GPU memory as it goes

    mkdir "$dir"/{lib,bin,old,new}
    cp /usr/local/lib/libcedana-runc.so "$dir/lib"
    cp /usr/local/bin/criu "$dir/bin"
    cp /usr/local/lib/libcedana-gpu.so /usr/local/bin/cedana-gpu-controller "$dir/old"
    cp "$dir"/old/* "$dir/new"
    echo >>"$dir/new/libcedana-gpu.so" # another build, as far as anyone can tell
    export CEDANA_PLUGINS_LIB_DIR="$dir/lib" CEDANA_PLUGINS_BIN_DIR="$dir/bin"

    (cd "$dir/old" && cedana plugin install gpu)
    cedana run runc --no-server --detach --bundle "$bundle" --gpu-enabled "$id" > >(cat >>"$log" 3>&-) 2>&1 </dev/null
    sleep 5

    (cd "$dir/new" && cedana plugin install gpu)
    cmp "$dir/lib/libcedana-gpu.so" "$dir/new/libcedana-gpu.so"
    cedana dump runc "$id" --no-server --dir "$dir" --name dump --compression none
    runc delete --force "$id"

    value=$(grep -c OK "$log")
    cedana restore runc --no-server --detach --path "$dir/dump" --id "$id" --bundle "$bundle" > >(cat >>"$log" 3>&-) 2>&1 </dev/null
    sleep 5

    run cat "$log"
    refute_output --partial "MISMATCH"
    assert [ "$(grep -c OK "$log")" -gt "$value" ]
    # On the build that's installed, and not the one it started with
    pid=$(runc state "$id" | jq .pid)
    cmp "/proc/$pid/root/usr/local/lib/libcuda.so.1" "$dir/new/libcedana-gpu.so"

    # Again, now that it runs on the build that's installed
    cedana dump runc "$id" --no-server --dir "$dir" --name dump2 --compression none
    runc delete --force "$id"
    value=$(grep -c OK "$log")
    cedana restore runc --no-server --detach --path "$dir/dump2" --id "$id" --bundle "$bundle" > >(cat >>"$log" 3>&-) 2>&1 </dev/null
    sleep 5
    refute grep MISMATCH "$log"
    assert [ "$(grep -c OK "$log")" -gt "$value" ]

    runc delete --force "$id"
    rm -rf "$dir"
}
