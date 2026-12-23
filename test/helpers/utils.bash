#!/bin/bash

# This is a helper file assumes its users are in the same directory as the Makefile

export WORKLOADS="test/workloads"

export KIBIBYTE=1024
export MEBIBYTE=$(( KIBIBYTE * 1024 ))
export GIBIBYTE=$(( MEBIBYTE * 1024 ))

export RED='\033[0;31m'
export YELLOW='\033[0;33m'
export BLUE='\033[0;34m'
export NC='\033[0m' # No Color

# Set it here because bats resets this to 0 for some reason. That's the reason we set
# BATS_RETRIES instead of BATS_TEST_RETRIES directly before calling bats.
export BATS_TEST_RETRIES=$BATS_RETRIES

# Determine output file descriptor once at initialization
# Use fd 3 if available (BATS), otherwise use stdout
if { true >&3; } 2>/dev/null; then
    OUTPUT_FD=3
else
    OUTPUT_FD=1
fi

load_lib() {
    load /usr/lib/bats/bats-"$1"/load
}

unix_nano() {
    date +%s%N
}

# Inverts the byte at offset of file, in place
flip_byte() {
    local file=$1
    local offset=$2
    local byte
    byte=$(od -An -tu1 -j "$offset" -N 1 "$file" | tr -d ' ')
    printf "\\$(printf '%03o' $((byte ^ 255)))" | dd of="$file" bs=1 seek="$offset" conv=notrunc status=none
}

random_free_port() {
    while true; do
        PORT=$(( ( RANDOM % 64511 ) + 1024 ));
        if ! ss -lntu | grep -q ":$PORT"; then
            echo $PORT; break;
        fi;
    done
}

random_sock() {
    echo "/tmp/$(unix_nano)"
}

pid_from_port() {
    local port=$1
    lsof -t -i:"$port"
}

kill_at_port() {
    local port=$1
    local signal=${2:-9}
    pid=$(pid_from_port "$port")
    kill -"$signal" "$pid"
}

pid_from_sock() {
    local sock=$1
    fuser "$sock" | awk '{print $2}'
}

kill_at_sock() {
    local sock=$1
    local signal=${2:-9}
    fuser "$sock" -k -"$signal"
}

path_exists() {
    local path=$1
    [ -e "$path" ]
}

env_exists() {
    local var=$1
    [ -n "${!var}" ]
}

check_env() {
    local var=$1
    if ! env_exists "$var"; then
        error_log "Environment variable '$var' is not set."
        exit 1
    fi
}

cmd_exists() {
    command -v "$1" >/dev/null 2>&1
}

check_cmd() {
    local cmd=$1
    if ! cmd_exists "$cmd"; then
        error_log "Command '$cmd' is not available."
        exit 1
    fi
}

# Execute a function only once
# Usage: do_once <function_name>
# If the function is currently running, other calls to do_once will wait for it to finish
# If the function is already finished, it will not be executed again
do_once() {
    local func="$1"
    local lock="/tmp/$1.lock"

    if ! mkdir "$lock" 2>/dev/null; then
        while [ ! -d "$lock.done" ]; do
            sleep 0.2
        done
        return
    fi

    "$func"
    mkdir "$lock.done"
}

pid_exists() {
    local pid=$1
    if [ -z "$pid" ]; then
        return 1
    fi
    kill -0 "$pid" 2>/dev/null
}

# Wait for a PID to exist, with a timeout (default 60 seconds)
wait_for_pid() {
    local pid=$1
    local timeout=${2:-60}
    local interval=1
    local elapsed=0

    while ! kill -0 "$pid" 2>/dev/null; do
        if (( elapsed >= timeout )); then
            return 1
        fi
        sleep "$interval"
        ((elapsed += interval))
    done

    return 0
}

# Wait for a PID to not exist, with a timeout (default 60 seconds)
wait_for_no_pid() {
    local pid=$1
    local timeout=${2:-60}
    local interval=1
    local elapsed=0

    while kill -0 "$pid" 2>/dev/null; do
        if (( elapsed >= timeout )); then
            return 1
        fi
        sleep "$interval"
        ((elapsed += interval))
    done

    return 0
}

# Wait for a cmd to start returning zero exit code, then return the output.
wait_for_cmd() {
    local timeout=${1:-60}
    local interval=2
    shift 1
    local elapsed=0
    debug_log "Waiting for '$*' (timeout: $timeout seconds)"
    # Remove quotes from single argument case
    if [ "$#" -eq 1 ]; then
        local cmd=$1
        while ! eval "$cmd" 2> /dev/null; do
            if (( elapsed >= timeout )); then
                error_log "Timed out waiting for '$cmd' to succeed after $timeout seconds"
                return 1
            fi
            sleep "$interval"
            ((elapsed += interval))
        done
    else
        while ! "$@" 2> /dev/null; do
            if (( elapsed >= timeout )); then
                error_log "Timed out waiting for '$*' to succeed after $timeout seconds"
                return 1
            fi
            sleep "$interval"
            ((elapsed += interval))
        done
    fi
    debug_log "'$*' succeeded after $elapsed seconds"

    return 0
}

# Same as wait_for_cmd, but waits for the command to fail instead of succeed.
wait_for_cmd_fail() {
    local timeout=${1:-60}
    local interval=2
    shift 1
    local elapsed=0
    debug_log "Waiting for '$*' to fail (timeout: $timeout seconds)"
    # Remove quotes from single argument case
    if [ "$#" -eq 1 ]; then
        local cmd=$1
        while eval "$cmd" 2> /dev/null; do
            if (( elapsed >= timeout )); then
                error_log "Timed out waiting for '$cmd' to fail after $timeout seconds"
                return 1
            fi
            sleep "$interval"
            ((elapsed += interval))
        done
    else
        while "$@" 2> /dev/null; do
            if (( elapsed >= timeout )); then
                error_log "Timed out waiting for '$*' to fail after $timeout seconds"
                return 1
            fi
            sleep "$interval"
            ((elapsed += interval))
        done
    fi
    debug_log "'$*' failed (as expected) after $elapsed seconds"

    return 0
}

# Wait for a file to exist, with a timeout (default 60 seconds)
wait_for_file() {
    local file=$1
    local timeout=${2:-60}
    local interval=1
    local elapsed=0

    debug_log "Waiting for file '$file' to exist (timeout: $timeout seconds)"

    while [ ! -e "$file" ]; do
        if (( elapsed >= timeout )); then
            error_log "Timed out waiting for file '$file' to exist after $timeout seconds"
            return 1
        fi
        sleep "$interval"
        ((elapsed += interval))
    done

    debug_log "File '$file' exists after $elapsed seconds"
    return 0
}

# Stops a test's workload (one it started itself, not a job of the daemon's) and its children,
# whether the originals or restored ones (a restore keeps their pids). For teardown, so a
# test that fails half-way doesn't leave them running.
stop_workload() {
    local pid="${1:-}"
    [ -n "$pid" ] || return 0
    pkill -KILL -P "$pid" 2>/dev/null || true
    kill -KILL "$pid" 2>/dev/null || true
}

info_log() {
    local message="$1"
    echo -e "${BLUE}$message${NC}" >&"${OUTPUT_FD}"
}

warn_log() {
    local message="$1"
    echo -e "${YELLOW}[WARN] $message${NC}" >&"${OUTPUT_FD}"
}

# Where report_warning records warnings, one JSON object per line. CI uploads it beside the
# job's report, and cedana-test-summary shows them next to the suite's results.
export WARNINGS_FILE="${WARNINGS_FILE:-/tmp/warnings.jsonl}"

# A warn_log that also shows in the CI summary, for problems that don't fail a test (yet).
# The detail (optional, multi-line) is logged indented.
report_warning() {
    local title="$1"
    local detail="${2:-}"
    warn_log "$title"
    if [ -n "$detail" ]; then
        while IFS= read -r line; do warn_log "  $line"; done <<<"$detail"
    fi
    jq -nc --arg title "$title" --arg detail "$detail" --arg test "${BATS_TEST_DESCRIPTION:-}" \
        '{title: $title} + ({detail: $detail, test: $test} | with_entries(select(.value != "")))' \
        >>"$WARNINGS_FILE" 2>/dev/null || true
}

debug_log() {
    local message="$1"
    if [ "$DEBUG" == "1" ]; then
        echo -e "${YELLOW}[DEBUG] $message${NC}" >&"${OUTPUT_FD}"
    fi
}

error_log() {
    local message="$1"
    if [ "$DEBUG" == "1" ]; then
        echo -e "${RED}[ERROR] $message${NC}" >&"${OUTPUT_FD}"
    else
        echo -e "${RED}[ERROR] $message${NC}" >&2
    fi
}

info() {
    if [ "$#" -eq 1 ]; then
        eval "$1" >&"${OUTPUT_FD}" 2>&1
    else
        "$@" >&"${OUTPUT_FD}" 2>&1
    fi
}

debug() {
    if [ "$DEBUG" == "1" ]; then
        if [ "$#" -eq 1 ]; then
            eval "$1" >&"${OUTPUT_FD}" 2>&1
        else
            "$@" >&"${OUTPUT_FD}" 2>&1
        fi
    else
        if [ "$#" -eq 1 ]; then
            eval "$1" >&2
        else
            "$@" >&2
        fi
    fi
}

error() {
    if [ "$DEBUG" == "1" ]; then
        if [ "$#" -eq 1 ]; then
            eval "$1" >&"${OUTPUT_FD}" 2>&1
        else
            "$@" >&"${OUTPUT_FD}" 2>&1
        fi
    else
        if [ "$#" -eq 1 ]; then
            eval "$1" >&2
        else
            "$@" >&2
        fi
    fi
}
