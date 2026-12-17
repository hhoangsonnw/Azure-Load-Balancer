#!/bin/bash
set -eu
export LC_ALL=C

fail() {
    local status=$1
    shift
    printf '%s\n' "$*" >&2
    exit "$status"
}

[[ $# == 1 && $1 =~ ^[a-z0-9][a-z0-9-]*$ ]] || fail 2 'Usage: experiments/pilot.sh <name> ([a-z0-9][a-z0-9-]*)'
[[ ${RATE-} =~ ^0*[1-9][0-9]*$ ]] || fail 2 'RATE must be a positive integer'
rate_digits=${RATE#"${RATE%%[!0]*}"}
(( ${#rate_digits} <= 18 )) || fail 2 'RATE must be a positive integer'
[[ ${VUS-} =~ ^0*[1-9][0-9]*$ ]] || fail 2 'VUS must be a positive integer'
[[ ${DURATION-} =~ ^0*[1-9][0-9]*s$ ]] || fail 2 'DURATION must be a positive whole number of seconds (e.g. 60s)'
# PB-26 (E03): an optional spike, only for SCENARIO=E03 so that an exported HIGH_RATE cannot turn another campaign's runs
# into spikes. Empty counts as unset, so an inherited empty HIGH_RATE changes nothing.
HIGH_RATE=${HIGH_RATE-}
high_rate_args=()
if [[ -n $HIGH_RATE ]]; then
    [[ $HIGH_RATE =~ ^0*[1-9][0-9]*$ ]] || fail 2 'HIGH_RATE must be a positive integer'
    high_digits=${HIGH_RATE#"${HIGH_RATE%%[!0]*}"}
    (( ${#high_digits} <= 18 )) || fail 2 'HIGH_RATE must be a positive integer'
    ((10#$high_digits > 10#$rate_digits)) || fail 2 'HIGH_RATE must be greater than RATE'
    [[ ${SCENARIO-} == E03 ]] || fail 2 'HIGH_RATE is only for SCENARIO=E03'
    dur_digits=${DURATION%s}
    dur_digits=${dur_digits#"${dur_digits%%[!0]*}"}
    [[ $dur_digits == 180 ]] || fail 2 'DURATION must be 180s when HIGH_RATE is set (the spike takes 180 s)'
    high_rate_args=(-e "HIGH_RATE=$HIGH_RATE")
fi
WARMUP=${WARMUP-30s}
[[ $WARMUP =~ ^0*([3-5][0-9]|60)s$ ]] || fail 2 'WARMUP must be in whole seconds from 30s to 60s'
TARGET=${TARGET-http://proxy:8080}
WEAK=${WEAK-none}
MIX=${MIX-light}
MIN_SUCCESS=${MIN_SUCCESS-10000}
[[ $MIN_SUCCESS == 10000 || $MIN_SUCCESS == 0 ]] || fail 2 'MIN_SUCCESS must be 10000 or 0'
min_success_args=(-e "MIN_SUCCESS=$MIN_SUCCESS")
PROXY_CONFIG=${PROXY_CONFIG-config/proxy.compose.json}
WORKER_CONFIG=${WORKER_CONFIG-config/worker.json}
FAULTS=${FAULTS-}
RESULTS=${RESULTS-results/raw}
case $RESULTS in
    results/raw|results/pilot) ;;
    *) fail 2 'RESULTS must be results/raw or results/pilot' ;;
esac
if [[ $RESULTS == results/pilot ]]; then
    export CLOUDADAPT_PILOT_RESULTS_DIR=../results/pilot
else
    export CLOUDADAPT_PILOT_RESULTS_DIR=../results/raw
fi
export CLOUDADAPT_PILOT_PROXY_CONFIG=$PROXY_CONFIG CLOUDADAPT_PILOT_WORKER_CONFIG=$WORKER_CONFIG
decimal_seed='^(0|[1-9][0-9]*)$'
case $TARGET in
    http://proxy:8080|http://worker[123]:8080) ;;
    *) fail 2 'TARGET must be http://proxy:8080 or http://worker[123]:8080' ;;
esac
case $WEAK in
    none|a) ;;
    *) fail 2 'WEAK must be none or a' ;;
esac
case $MIX in
    light|cpu|io) ;;
    e04)
        [[ ${SEED-1} =~ $decimal_seed ]] || fail 2 'SEED must be 0 or a positive decimal integer without leading zeros for MIX=e04'
        ;;
    *) fail 2 'MIX must be light, e04, cpu or io' ;;
esac
export POLICY=${POLICY:-rr} SEED=${SEED:-1}

scenario=${SCENARIO-pilot}
[[ $scenario =~ ^[A-Za-z0-9][A-Za-z0-9._-]*$ && $scenario != unavailable && $scenario != not_applicable ]] ||
    fail 2 'SCENARIO must be a non-reserved identifier ([A-Za-z0-9][A-Za-z0-9._-]*)'

name=$1
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
source "$root/experiments/lab-lock.sh"
hold_lab pilot "$BASH" "$root/experiments/pilot.sh" "$@"
raw=$root/results/raw
results_root=$root/$RESULTS
run_dir=$results_root/$name
if [[ $RESULTS == results/pilot ]]; then
    csv=$results_root/runs.csv
else
    csv=$root/results/runs.csv
fi
env_file=$run_dir/env.json
summary_file=$run_dir/summary.json

check_folder() {
    [[ ! -e $run_dir && ! -L $run_dir ]] || fail 2 "Output already exists: $run_dir"
}

check_folder
# The Compose project and its published ports are shared by every run name.
mkdir -p "$raw" "$results_root" 9>&-
lock=$raw/.pilot-lock
mkdir "$lock" 9>&- || fail 1 "Cannot acquire the pilot lock: $lock"
runrecord=$lock/runrecord
compose=(docker compose -f "$root/deploy/compose.yaml")
[[ $WEAK == none ]] || compose+=(-f "$root/deploy/weak-$WEAK.yaml")
compose+=(--project-name cloudadapt)
lab_started=no
summary_writable=no
run_pid= tee_pid= sampler_pid= phases_pid= awake_pid=
phases_launching=no phases_failed=no events_captured=no
fault_plan=$lock/fault-plan.json
phase_journal=$lock/phases.jsonl
phases_ready=$lock/phases-ready
event_reasons='[]'
launching=no wait_again=no
interrupted= signal_status=
k6_container=cloudadapt-k6-$name

# Docker and Go can re-enable signals that Bash ignores during capture and cleanup.
# chmod, cat, grep, rm and rmdir keep the inherited ignored signals.
isolated() {
    "$runrecord" exec "$@" </dev/null
}

interrupt() {
    if [[ -z $phases_pid && $phases_launching == yes ]]; then
        phases_pid=$!
    fi
    # A signal can land after Bash starts the job but before run_pid is assigned.
    if [[ -z $run_pid && $launching == yes && $! != "$sampler_pid" ]]; then
        run_pid=$!
    fi
    [[ -n $run_pid ]] || exit "$2"
    [[ $wait_again == no ]] || return 0
    wait_again=yes
    trap '' INT TERM HUP
    if kill -0 "$run_pid" 2>/dev/null; then
        interrupted=$1 signal_status=$2
        # Stop scheduling immediately while k6 flushes its summary.
        if [[ -n $phases_pid ]]; then
            kill -TERM "$phases_pid" 2>/dev/null || :
        fi
        # Signal k6 itself so it can flush its summary before Compose exits.
        isolated docker kill --signal "$1" "$k6_container" >/dev/null 2>&1 ||
            kill -TERM "$run_pid" 2>/dev/null || :
    fi
}
finish_phases() {
    if [[ -n $phases_pid ]]; then
        kill -TERM "$phases_pid" 2>/dev/null || :
        wait "$phases_pid" || phases_failed=yes
        phases_pid=
    fi
}

capture_events() {
    events_captured=yes
    isolated "${compose[@]}" logs --no-color --timestamps "${services[@]}" > "$run_dir/services.log" 2>&1 9>&- || logs_failed=yes
    if ! event_reasons=$(exec 9>&-; isolated "$runrecord" events "$run_dir" "$fault_plan" "$phase_journal"); then
        event_reasons='["events.jsonl could not be built"]'
    fi
}

cleanup() {
    trap '' INT TERM HUP
    exec 3>&- 4<&- 5>&-
    local pid
    for pid in "$sampler_pid" "$run_pid" "$tee_pid"; do
        if [[ -n $pid ]]; then
            kill -TERM "$pid" 2>/dev/null || :
            wait "$pid" 2>/dev/null || :
        fi
    done
    finish_phases
    if [[ $lab_started == yes && -d $run_dir && $events_captured == no ]]; then
        capture_events
    fi
    if [[ $summary_writable == yes ]]; then
        chmod go-w "$summary_file" 9>&- || printf '%s\n' "Could not restrict $summary_file" >&2
    fi
    if [[ $lab_started == yes ]]; then
        # Compose treats the finished one-off k6 container as an orphan.
        isolated "${compose[@]}" --profile pilot down --remove-orphans ||
            printf '%s\n' 'Could not remove the pilot containers' >&2
    fi
    if [[ -n $awake_pid ]]; then
        kill -TERM "$awake_pid" 2>/dev/null || :
        wait "$awake_pid" 2>/dev/null || :
    fi
    rm -f "$runrecord" "$lock/k6-output" "$lock/inspect-error" "$fault_plan" "$phase_journal" "$phases_ready" 9>&-
    rmdir "$lock" 9>&-
}
trap cleanup EXIT
trap 'interrupt SIGINT 130' INT
trap 'interrupt SIGTERM 143' TERM
trap 'interrupt SIGHUP 129' HUP
# tee and Compose can write from background jobs even on a terminal with tostop.
trap '' TTOU

check_folder
(exec 9>&-; cd "$root" && go build -o "$runrecord" ./cmd/runrecord)
"$runrecord" check "$csv" "$name" 9>&-
identity=$(exec 9>&-; "$runrecord" identity "$root" "$PROXY_CONFIG" "$WORKER_CONFIG") || fail 2 'Invalid run config'
"$runrecord" fault-plan "$root" "$PROXY_CONFIG" "$DURATION" "$FAULTS" > "$fault_plan" 9>&- || fail 2 'Invalid fault plan'
read -r git_commit config_hash <<< "$identity"

monitoring=$(exec 9>&-; isolated docker ps --format '{{.Image}}{{if eq (.Label "com.docker.compose.project") "cloudadapt"}} {{.Label "com.docker.compose.service"}}{{end}}') ||
    fail 2 'Could not determine whether Prometheus or Grafana is running'
while read -r image service; do
    case $service in
        prometheus|grafana) fail 2 "Stop the lab's $service container before starting a pilot" ;;
    esac
    repository=${image%%@*}
    if [[ ${repository##*/} =~ ^(grafana(-oss|-enterprise)?|prometheus)(:[^/]+)?$ ]]; then
        fail 2 "Stop the running $image container before starting a pilot"
    fi
done <<< "$monitoring"
command -v caffeinate >/dev/null || fail 2 'caffeinate is required to run a pilot'
"$runrecord" exec caffeinate -is -w "$$" </dev/null >/dev/null 9>&- &
awake_pid=$!

services=(proxy worker1 worker2 worker3)
lab_started=yes
"${compose[@]}" --profile pilot down --remove-orphans
"${compose[@]}" up -d --build "${services[@]}"

for ((attempt = 1; attempt <= 30; attempt++)); do
    if code=$(exec 9>&-; curl --silent --output /dev/null --write-out '%{http_code}' --max-time 1 \
        http://127.0.0.1:18080/light) && [[ $code == 200 ]]; then
        break
    fi
    [[ $attempt -lt 30 ]] || fail 1 'Proxy /light did not return HTTP 200 after 30 attempts'
    sleep 1 9>&-
done

mkdir -m 755 "$run_dir" 9>&-
workers_file=$run_dir/workers.json
isolated "$runrecord" workers-init "$workers_file" 9>&- || :
# k6 runs as a different, non-root UID. Give it write access only to the export.
: > "$summary_file"
summary_writable=yes
chmod a+w "$summary_file" 9>&-
mkfifo "$lock/k6-output" 9>&-
: > "$run_dir/k6_cpu.log"
logs_failed=no
phases_launching=yes
(
    # Only a fault schedule can still mutate the lab after the pilot dies.
    if [[ -z $FAULTS ]]; then
        exec 9>&-
        unset CLOUDADAPT_PILOT_PID
    else
        export CLOUDADAPT_PILOT_PID=$$
    fi
    exec "$runrecord" exec "$runrecord" phases "$fault_plan" "$run_dir/k6.log" "$phase_journal" "$phases_ready"
) </dev/null &
phases_pid=$! phases_launching=no
while [[ $FAULTS == *:start:* && ! -e $phases_ready ]]; do
    kill -0 "$phases_pid" 2>/dev/null || fail 1 'Could not start measured phase and fault capture'
    sleep 0.1 9>&-
done
# Open both FIFO ends here so either job can exit without stranding the other in open.
exec 3<>"$lock/k6-output"
exec 4<"$lock/k6-output" 5>"$lock/k6-output" 3>&-
"$runrecord" exec tee "$run_dir/k6.log" <&4 4<&- 5>&- 9>&- &
tee_pid=$!
exec 4<&-
"$runrecord" exec "$runrecord" sample "$run_dir/k6.log" "$run_dir/k6_cpu.log" "$k6_container" "$DURATION" "$workers_file" "$POLICY" "$TARGET" </dev/null 5>&- 9>&- &
sampler_pid=$!
started_at=$(exec 9>&-; date -u '+%Y-%m-%dT%H:%M:%SZ')
k6_exit_code=0
launching=yes
"$runrecord" exec "${compose[@]}" --profile pilot run -T --no-deps --name "$k6_container" k6 run \
    -e "TARGET=$TARGET" -e "MIX=$MIX" -e "SEED=$SEED" -e "RATE=$RATE" -e "WARMUP=$WARMUP" \
    -e "DURATION=$DURATION" -e "VUS=$VUS" "${min_success_args[@]+"${min_success_args[@]}"}" \
    "${high_rate_args[@]+"${high_rate_args[@]}"}" --log-format=raw \
    "--summary-export=/results/$name/summary.json" /scripts/pilot.js </dev/null >&5 5>&- 2>&1 &
run_pid=${run_pid:-$!} launching=no
exec 5>&-
wait "$run_pid" || k6_exit_code=$?
# Preserve capture and the CSV append if a terminal signal arrives after k6 exits.
trap '' INT TERM HUP
if [[ $wait_again == yes ]]; then
    # A trap can make wait return before Compose has exited.
    k6_exit_code=0
    wait "$run_pid" || k6_exit_code=$?
fi
ended_at=$(exec 9>&-; date -u '+%Y-%m-%dT%H:%M:%SZ')
if ! kill -0 "$awake_pid" 2>/dev/null; then
    printf '%s\n' 'caffeinate exited before the pilot finished' >&2
    logs_failed=yes
fi
run_pid=
run_exit_status=${signal_status:-$k6_exit_code}
archive_failure() {
    local status=$run_exit_status
    [[ $status != 0 ]] || status=1
    fail "$status" "$1"
}
kill -TERM "$sampler_pid" 2>/dev/null || :
sampling_failed=no
# SIGTERM can arrive before the sampler installs its signal handler.
wait "$sampler_pid" || [[ $? == 143 ]] || sampling_failed=yes
sampler_pid=
if chmod go-w "$summary_file" 9>&-; then
    summary_writable=no
else
    logs_failed=yes
fi
wait "$tee_pid" || logs_failed=yes
tee_pid=
finish_phases
capture_events

docker_info=$(exec 9>&-; isolated docker info --format '{"server_version":{{json .ServerVersion}},"operating_system":{{json .OperatingSystem}},"ncpu":{{json .NCPU}},"mem_total_bytes":{{json .MemTotal}}}') || docker_info=null
container_format='{"name":{{json (slice .Name 1)}},"image":{{json .Config.Image}},"status":{{json .State.Status}},"cpuset_cpus":{{json .HostConfig.CpusetCpus}},"nano_cpus":{{json .HostConfig.NanoCpus}},"cpu_quota":{{json .HostConfig.CpuQuota}},"cpu_period":{{json .HostConfig.CpuPeriod}}}'
containers=
separator=
for service in "${services[@]}" "$k6_container"; do
    if [[ $service == "$k6_container" ]]; then
        container=$k6_container
    else
        container=$(exec 9>&-; isolated "${compose[@]}" ps -a -q "$service") || container=
    fi
    if [[ -z $container ]] || ! metadata=$(exec 9>&-; isolated docker inspect --format "$container_format" "$container" 2>"$lock/inspect-error"); then
        if [[ -n $container ]]; then cat "$lock/inspect-error" >&2 9>&-; fi
        printf '%s has no inspectable container\n' "$service" >&2
        # A missing container can still have run if its raw output shows k6 started.
        if [[ $service == "$k6_container" && ! -s $summary_file && ! -s $run_dir/k6_cpu.log ]] &&
            grep -Eq 'No such (object|container)' "$lock/inspect-error" 9>&- &&
            ! grep -Eq 'execution: local$|^measure_start$' "$run_dir/k6.log" 9>&-; then
            archive_failure 'k6 container never started'
        fi
        continue
    fi
    if [[ $service == "$k6_container" && $metadata == *',"status":"created","cpuset_cpus":'* ]]; then
        archive_failure 'k6 container never started'
    fi
    if [[ $service != "$k6_container" && $metadata != *',"status":"running","cpuset_cpus":'* ]]; then
        printf '%s is not running\n' "$service" >&2
    fi
    if [[ $metadata == *'"cpuset_cpus":"",'* ]]; then
        printf '%s has an empty cpuset_cpus\n' "$service" >&2
    fi
    containers=$containers$separator$metadata
    separator=,
done

json_string() {
    local value=$1 result= character i
    for ((i = 0; i < ${#value}; i++)); do
        character=${value:i:1}
        case $character in
            '"'|\\) result=$result\\$character ;;
            [[:cntrl:]]) printf -v character '\\u%04x' "'$character"; result=$result$character ;;
            *) result=$result$character ;;
        esac
    done
    printf '"%s"' "$result"
}

# Record ordinary seeds as numbers and preserve any other seed flag verbatim.
seed_json=$SEED
[[ $SEED =~ $decimal_seed ]] || seed_json=$(json_string "$SEED")
rate=${RATE#"${RATE%%[!0]*}"}
high_rate_json=
[[ -z $HIGH_RATE ]] || high_rate_json=,\"high_rate_per_s\":${HIGH_RATE#"${HIGH_RATE%%[!0]*}"}
vus=${VUS#"${VUS%%[!0]*}"}
(
    exec 9>&-
    set -C
    printf '{\n  "name":"%s",\n  "started_at":"%s",\n  "ended_at":"%s",\n  "git_commit":"%s",\n  "config_hash":"%s",\n  "scenario":"%s",\n  "docker":%s,\n  "load":{"policy":%s,"seed":%s,"rate_per_s":%s%s,"warmup":"%s","duration":"%s","vus":%s,"min_success":%s,"target":"%s","weak":"%s","mix":"%s","faults":%s,"proxy_config":%s,"worker_config":%s},\n  "containers":[%s],\n  "k6_exit_code":%d\n}\n' \
        "$name" "$started_at" "$ended_at" "$git_commit" "$config_hash" "$scenario" \
        "$docker_info" "$(json_string "$POLICY")" "$seed_json" \
        "$rate" "$high_rate_json" "$WARMUP" "$DURATION" "$vus" "$MIN_SUCCESS" "$TARGET" "$WEAK" "$MIX" \
        "$(json_string "$FAULTS")" "$(json_string "$PROXY_CONFIG")" "$(json_string "$WORKER_CONFIG")" \
        "$containers" "$k6_exit_code" > "$env_file"
) || archive_failure "Could not write $env_file"
valid=$(exec 9>&-; isolated "$runrecord" write "$run_dir" "$csv" "$interrupted" "$logs_failed" "$sampling_failed" "$event_reasons" "$phases_failed") ||
    archive_failure "Could not write run record for $name"
[[ $run_exit_status == 0 ]] || exit "$run_exit_status"
[[ $logs_failed == no ]] || fail 1 "Could not capture all logs for $name"
[[ $valid == true ]]
