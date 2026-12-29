#!/usr/bin/env bats

# uninstall.sh against a node's root at /host, so it runs only as root in a container:
#
#   make test-scripts

SCRIPT="$BATS_TEST_DIRNAME/uninstall.sh"
BIN=/host/usr/local/bin

setup() {
    if [ ! -f /.dockerenv ] || [ "$(id -u)" != 0 ] || [ -e /host ]; then
        skip "needs root in a container, without a /host"
    fi
    export CEDANA_PLUGINS_BIN_DIR=/usr/local/bin CEDANA_PLUGINS_LIB_DIR=/usr/local/lib
    mkdir -p $BIN /host/usr/local/lib /host/etc /host/var/lib/kubelet
    touch $BIN/cedana $BIN/cedana-oci-runtime $BIN/criu $BIN/kubectl /host/usr/local/lib/libcedana-runc.so
}

teardown() {
    [ -n "$CEDANA_PLUGINS_BIN_DIR" ] && rm -rf /host
}

@test "Cedana's programs are removed from the node, and nobody else's" {
    run bash "$SCRIPT"
    echo "$output"
    [ "$status" -eq 0 ]
    [ "$(ls $BIN)" = kubectl ]
    [ -z "$(ls /host/usr/local/lib)" ]
}

@test "containers that still run can be stopped after it" {
    task=/host/run/k3s/containerd/io.containerd.runtime.v2.task/k8s.io/c1
    mkdir -p "$task"
    echo '{"binary_name":"/usr/local/bin/cedana-oci-runtime"}' >"$task/options.json"
    run bash "$SCRIPT"
    [ "$status" -eq 0 ]
    [ "$($BIN/cedana-oci-runtime --version)" = "$(runc --version)" ]

    rm -r "$task"
    run bash "$SCRIPT"
    [ "$(ls $BIN)" = kubectl ]
}
