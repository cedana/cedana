#!/usr/bin/env bats

# This file assumes its being run from the same directory as the Makefile
#
# A checkpoint restores as long as the format of each of its parts is one of the last five. A checkpoint of
# every set of formats is kept, with all it needs to run, and restored here with this build: so CI fails when
# a change to what a part writes, or to what the GPU library keeps in a workload, forgets to raise its format,
# and when a format that is promised can't be read any more. Runs on main keep the first of each set.
#
# bats file_tags=gpu,runc,formats

load ../../helpers/utils
load ../../helpers/daemon
load ../../helpers/runc
load ../../helpers/gpu

load_lib support
load_lib assert
load_lib file

# Where they are kept. A directory, KEPT_CHECKPOINTS, to try this out.
KEPT_BUCKET=checkpoints-ci
KEPT_READ=5 # as Behind in pkg/manifest and the formats of cedana-propagator

setup_file() {
    trap_gpu_signals
    if ! cmd_exists nvidia-smi; then
        skip "GPU not available"
    fi
    if [ -z "$KEPT_CHECKPOINTS" ] && { ! env_exists AWS_ACCESS_KEY_ID || ! env_exists AWS_SECRET_ACCESS_KEY; }; then
        skip "AWS credentials not set"
    fi
    setup_file_daemon
}

# A daemon cleans up what the controllers of killed containers leave
setup() {
    setup_daemon
}

teardown() {
    [ -z "$id" ] || runc delete --force "$id" 2>/dev/null || true
    teardown_daemon
    check_gpu_signals
}

teardown_file() {
    teardown_file_daemon
}

# s3 <key or ?query> [curl option...]
s3() {
    local region=${AWS_REGION:-us-east-1}
    curl -fsS --retry 3 --aws-sigv4 "aws:amz:$region:s3" --user "$AWS_ACCESS_KEY_ID:$AWS_SECRET_ACCESS_KEY" \
        "https://$KEPT_BUCKET.s3.$region.amazonaws.com/$1" "${@:2}"
}

# The names of those kept on a machine like this one: a newer CUDA's don't restore on an older
kept_prefix() { echo "formats/$(dpkg --print-architecture)/cuda-$(nvidia-smi --query-gpu=driver_version --format=csv,noheader | head -n1 | cut -d. -f1)/"; }
kept_list() {
    if [ -n "$KEPT_CHECKPOINTS" ]; then
        (cd "$KEPT_CHECKPOINTS" && find "$(kept_prefix)" -name '*.tar.gz' 2>/dev/null) || true
    else
        local list
        list=$(s3 "?list-type=2&prefix=$(kept_prefix | sed 's|/|%2F|g')") || return 1
        grep -oP '(?<=<Key>)[^<]+\.tar\.gz' <<<"$list" || true
    fi
}
kept_get() { if [ -n "$KEPT_CHECKPOINTS" ]; then cp "$KEPT_CHECKPOINTS/$1" "$2"; else s3 "$1" -o "$2"; fi; }
kept_put() { if [ -n "$KEPT_CHECKPOINTS" ]; then install -D "$2" "$KEPT_CHECKPOINTS/$1"; else s3 "$1" -T "$2"; fi; }

# formats_of <dump>: as cedana=1,criu=1,gpu=1
formats_of() { jq -r '[.Parts | to_entries[] | select((.value.Format // 0) > 0) | "\(.key)=\(.value.Format)"] | sort | join(",")' "$1.manifest.json"; }

# format_bundle <dir>: a container that needs nothing of this image, in <dir>
format_bundle() {
    local program=/cedana-samples/gpu_smr/cuda_graph_loop file
    mkdir -p "$1"/rootfs/{proc,dev,sys,tmp,run,usr/lib,usr/local/lib,usr/local/bin}
    cp "$program" "$1/rootfs/"
    for file in $( (ldd "$program"; ldd /usr/local/bin/cedana-gpu-controller) | grep -oP '/\S+(?= \(0x)' | sort -u); do
        install -D "$(realpath "$file")" "$1/rootfs$file"
    done
    jq '.process.args = ["/cuda_graph_loop"] | .root.path = "rootfs"' "$BUNDLE_CUDA/config.json" >"$1/config.json"
}

@test "[$GPU_INFO] checkpoints kept of each set of formats restore with this build" {
    local kept dir formats name now part behind was failed=0
    dir=$(mktemp -d)

    # What this build writes
    format_bundle "$dir/this"
    id=$(unix_nano)
    (cd "$dir/this" && exec cedana run runc --no-server --detach --bundle "$dir/this" --gpu-enabled "$id" > >(cat >>"$dir/log" 3>&-) 2>&1 </dev/null 3>&-)
    sleep 6
    grep -q OK "$dir/log" || { cat "$dir/log"; false; }
    cedana dump runc "$id" --no-server --dir "$dir/this" --name dump --compression none
    runc delete --force "$id"
    now=$(formats_of "$dir/this/dump")
    echo "this build writes $now"

    kept=$(kept_list)
    for name in $kept; do
        mkdir "$dir/kept"
        kept_get "$name" "$dir/kept.tar.gz"
        tar -xzf "$dir/kept.tar.gz" -C "$dir/kept" --no-same-owner
        formats=$(formats_of "$dir/kept/dump")
        # Whether each part is one this build reads
        was=read
        for part in ${formats//,/ }; do
            behind=$(($(tr , '\n' <<<"$now" | sed -n "s/^${part%=*}=//p") - ${part#*=}))
            ((behind >= 0 && behind < KEPT_READ)) || was=refused
        done
        id=$(unix_nano)
        : >"$dir/log"
        if (cd "$dir/kept" && exec cedana restore runc --no-server --detach --path "$dir/kept/dump" --id "$id" --bundle "$dir/kept" > >(cat >>"$dir/log" 3>&-) 2>&1 </dev/null 3>&-); then
            sleep 6
            if [ "$was" = refused ] || grep -q MISMATCH "$dir/log" || ! grep -q OK "$dir/log"; then
                failed=1
            fi
        elif [ "$was" = read ]; then
            failed=1
        fi
        echo "$formats ($name): to be $was, failed so far: $failed"
        [ "$failed" = 0 ] || tail -n 20 "$dir/log"
        runc delete --force "$id" 2>/dev/null || true
        rm -rf "$dir/kept" "$dir/kept.tar.gz"
        [ "$failed" = 0 ] || break
    done
    [ "$failed" = 0 ]

    # Only what is on main is a format to keep: a pull request may still change it
    name="$(kept_prefix)$(tr '=,' '-_' <<<"$now").tar.gz"
    if [[ "$GITHUB_REF" == refs/heads/main || -n "$KEPT_CHECKPOINTS" ]] && ! grep -qxF "$name" <<<"$kept"; then
        tar -czf "$dir/new.tar.gz" -C "$dir/this" .
        kept_put "$name" "$dir/new.tar.gz"
        echo "kept $name"
    fi
    rm -rf "$dir"
}
