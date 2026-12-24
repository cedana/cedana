#!/usr/bin/env bats

# The NVIDIA driver detection and wait of install-plugins.sh against a fake PCI bus, a fake
# /proc/driver/nvidia/gpus and a fake ldconfig.
#
#   bats plugins/k8s/scripts/install-plugins.bats

SCRIPT="$BATS_TEST_DIRNAME/install-plugins.sh"

setup() {
    TMP="$(mktemp -d)"
    export PCI_DEVICES_DIR="$TMP/pci"
    export NVIDIA_PROC_GPUS="$TMP/proc/gpus"
    export NVIDIA_CHROOT_DIR="$TMP/run/driver"
    export NVIDIA_OPERATOR_LIBS="$TMP/run/operator-libs"
    export LDCONFIG="$TMP/bin/ldconfig"
    export NVIDIA_VALIDATIONS="$TMP/run/validations"
    mkdir -p "$TMP/bin" "$PCI_DEVICES_DIR/0000:00:00.0"
    echo 0x8086 >"$PCI_DEVICES_DIR/0000:00:00.0/vendor"
    # ldconfig -p lists libcuda.so.1 once the file $TMP/cuda-in-cache is there.
    cat >"$LDCONFIG" <<FAKE
#!/bin/bash
echo "libc.so.6 (libc6,x86-64) => /lib/x86_64-linux-gnu/libc.so.6"
[ -e "$TMP/cuda-in-cache" ] && echo "libcuda.so.1 (libc6,x86-64) => /usr/lib/x86_64-linux-gnu/libcuda.so.1"
exit 0
FAKE
    # chroot needs root: the fake one runs <root>/<command> on the host, and fails like the real
    # one when the root does not have the command.
    cat >"$TMP/bin/chroot" <<'FAKE'
#!/bin/bash
root="$1" cmd="$2"
shift 2
exec "$root$cmd" "$@"
FAKE
    # sleep returns at once and counts its calls, so a wait of minutes takes no time.
    cat >"$TMP/bin/sleep" <<FAKE
#!/bin/bash
echo x >>"$TMP/sleeps"
[ -x "$TMP/on-sleep" ] && "$TMP/on-sleep"
exit 0
FAKE
    chmod +x "$LDCONFIG" "$TMP/bin/chroot" "$TMP/bin/sleep"
    export PATH="$TMP/bin:$PATH"
    unset CEDANA_GPU_DRIVER_WAIT_SECONDS
}

teardown() {
    rm -rf "$TMP"
}

nvidia_pci() {
    mkdir -p "$PCI_DEVICES_DIR/0000:00:04.0"
    echo 0x10de >"$PCI_DEVICES_DIR/0000:00:04.0/vendor"
}

# driver_root makes a driver root whose linker cache lists libcuda.so.1 once
# $NVIDIA_CHROOT_DIR/cuda-in-cache is there.
driver_root() {
    mkdir -p "$NVIDIA_CHROOT_DIR/sbin"
    cat >"$NVIDIA_CHROOT_DIR/sbin/ldconfig" <<FAKE
#!/bin/bash
echo "libc.so.6 (libc6,x86-64) => /lib/x86_64-linux-gnu/libc.so.6"
[ -e "$NVIDIA_CHROOT_DIR/cuda-in-cache" ] && echo "libcuda.so.1 (libc6,x86-64) => /usr/lib64/libcuda.so.1"
exit 0
FAKE
    chmod +x "$NVIDIA_CHROOT_DIR/sbin/ldconfig"
}

sleeps() {
    if [ -e "$TMP/sleeps" ]; then wc -l <"$TMP/sleeps"; else echo 0; fi
}

# on_third_sleep makes the driver come late: its commands run at the third sleep of the wait.
on_third_sleep() {
    {
        echo '#!/bin/bash'
        echo "[ \"\$(wc -l <\"$TMP/sleeps\")\" -eq 3 ] || exit 0"
        echo "$1"
    } >"$TMP/on-sleep"
    chmod +x "$TMP/on-sleep"
}

# functions runs a command with only the functions of the script, without its body.
functions() {
    run bash -c "set -euo pipefail
        $(sed -n '/^has_no_nvidia_pci() {$/,/^}$/p; /^nvidia_driver_layout() {$/,/^}$/p; /^nvidia_operator_settled() {$/,/^}$/p; /^wait_for_nvidia_driver() {$/,/^}$/p' "$SCRIPT")
        $1"
}

# The script goes on to change the pipe limits of the host: only where it cannot.
script_to_the_end() {
    if [ -w /proc/sys/fs/pipe-max-size ]; then
        skip "the script would change the pipe limits of this host"
    fi
    run env CEDANA_PLUGINS_BUILDS=local "$@" bash "$SCRIPT"
}

@test "the layout is none while the driver is not loaded" {
    touch "$TMP/cuda-in-cache"
    functions nvidia_driver_layout
    [ "$status" -eq 1 ]
    [ -z "$output" ]
}

@test "the layout is none while the driver is loaded but libcuda.so.1 is nowhere" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_OPERATOR_LIBS"
    functions nvidia_driver_layout
    [ "$status" -eq 1 ]
}

@test "the layout follows where libcuda.so.1 is" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_OPERATOR_LIBS"
    touch "$NVIDIA_OPERATOR_LIBS/libcuda.so.1"
    functions nvidia_driver_layout
    [ "$output" = operator ]
    touch "$TMP/cuda-in-cache"
    functions nvidia_driver_layout
    [ "$output" = ldconfig ]
    driver_root
    functions nvidia_driver_layout
    [ "$output" = ldconfig ]
    touch "$NVIDIA_CHROOT_DIR/cuda-in-cache"
    functions nvidia_driver_layout
    [ "$output" = chroot ]
}

@test "the layout is none while the driver root has no libcuda.so.1" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_CHROOT_DIR"
    functions nvidia_driver_layout
    [ "$status" -eq 1 ]
    [ -z "$output" ]
    driver_root
    functions nvidia_driver_layout
    [ "$status" -eq 1 ]
    [ -z "$output" ]
}

@test "no wait with the variable unset or 0" {
    functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ -z "$output" ]
    CEDANA_GPU_DRIVER_WAIT_SECONDS=0 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$(sleeps)" -eq 0 ]
}

@test "the wait ends when a driver in the linker cache comes late" {
    on_third_sleep "mkdir -p '$NVIDIA_PROC_GPUS'; touch '$TMP/cuda-in-cache'"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=540 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$output" = "NVIDIA driver ready after 15s (ldconfig)" ]
}

@test "the wait ends when the GPU Operator's driver container comes late" {
    mkdir -p "$NVIDIA_PROC_GPUS"
    driver_root
    on_third_sleep "touch '$NVIDIA_CHROOT_DIR/cuda-in-cache'"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=540 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$output" = "NVIDIA driver ready after 15s (chroot)" ]
}

@test "a driver root that never gets libcuda.so.1 times out" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_CHROOT_DIR"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=20 functions wait_for_nvidia_driver
    [ "$status" -eq 1 ]
    [[ "$output" == *"no driver with libcuda.so.1 after 20s"* ]]
    [ "$(sleeps)" -eq 4 ]
}

@test "the wait ends when the driver libraries outside the linker cache come late" {
    mkdir -p "$NVIDIA_PROC_GPUS"
    on_third_sleep "mkdir -p '$NVIDIA_OPERATOR_LIBS'; touch '$NVIDIA_OPERATOR_LIBS/libcuda.so.1'"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=540 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$output" = "NVIDIA driver ready after 15s (operator)" ]
}

@test "a driver that is there needs no wait" {
    mkdir -p "$NVIDIA_PROC_GPUS"
    touch "$TMP/cuda-in-cache"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=540 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$output" = "NVIDIA driver ready after 0s (ldconfig)" ]
    [ "$(sleeps)" -eq 0 ]
}

@test "the script exits 1 at the timeout, before it installs a plugin" {
    nvidia_pci
    run env CEDANA_PLUGINS_BUILDS=local CEDANA_GPU_DRIVER_WAIT_SECONDS=20 bash "$SCRIPT"
    [ "$status" -eq 1 ]
    [[ "$output" == *"ERROR: NVIDIA device present, but no driver with libcuda.so.1 after 20s"* ]]
    [[ "$output" != *"Plugin build mode"* ]]
    [ "$(sleeps)" -eq 4 ]
}

@test "a node with no NVIDIA device does not wait" {
    script_to_the_end CEDANA_GPU_DRIVER_WAIT_SECONDS=540
    [[ "$output" == *"No NVIDIA PCI device on this node, no GPU plugin"* ]]
    [[ "$output" == *"Plugin build mode"* ]]
    [[ "$output" != *"ERROR: NVIDIA device present"* ]]
    [ "$(sleeps)" -eq 0 ]
}

@test "a GPU node with no driver does not wait when the variable is unset" {
    nvidia_pci
    script_to_the_end
    [[ "$output" == *"No NVIDIA driver with libcuda.so.1 found, skipping GPU driver check"* ]]
    [[ "$output" == *"Plugin build mode"* ]]
    [ "$(sleeps)" -eq 0 ]
}

@test "a GPU node whose driver comes late goes on to the driver check" {
    nvidia_pci
    on_third_sleep "mkdir -p '$NVIDIA_PROC_GPUS'; touch '$TMP/cuda-in-cache'"
    script_to_the_end CEDANA_GPU_DRIVER_WAIT_SECONDS=540
    [[ "$output" == *"NVIDIA driver ready after 15s (ldconfig)"* ]]
    [[ "$output" == *"CUDA driver library found!"* ]]
    [[ "$output" == *"Plugin build mode"* ]]
}

@test "with the GPU Operator, the wait also ends only once its toolkit is ready" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_VALIDATIONS" "$NVIDIA_OPERATOR_LIBS"
    touch "$NVIDIA_OPERATOR_LIBS/libcuda.so.1"
    on_third_sleep "touch '$NVIDIA_VALIDATIONS/toolkit-ready'"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=540 functions wait_for_nvidia_driver
    [ "$status" -eq 0 ]
    [ "$output" = "NVIDIA driver ready after 15s (operator)" ]
}

@test "a driver whose GPU Operator toolkit never gets ready times out with its own message" {
    mkdir -p "$NVIDIA_PROC_GPUS" "$NVIDIA_VALIDATIONS" "$NVIDIA_OPERATOR_LIBS"
    touch "$NVIDIA_OPERATOR_LIBS/libcuda.so.1"
    CEDANA_GPU_DRIVER_WAIT_SECONDS=20 functions wait_for_nvidia_driver
    [ "$status" -eq 1 ]
    [[ "$output" == *"the GPU Operator toolkit not ready after 20s"* ]]
}
