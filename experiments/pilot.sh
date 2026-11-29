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
[[ ${VUS-} =~ ^0*[1-9][0-9]*$ ]] || fail 2 'VUS must be a positive integer'
[[ ${DURATION-} =~ ^0*[1-9][0-9]*s$ ]] || fail 2 'DURATION must be a positive whole number of seconds (e.g. 60s)'
WARMUP=${WARMUP-30s}
[[ $WARMUP =~ ^0*([3-5][0-9]|60)s$ ]] || fail 2 'WARMUP must be in whole seconds from 30s to 60s'
export POLICY=${POLICY:-rr} SEED=${SEED:-1}

name=$1
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
raw=$root/results/raw
env_file=$raw/$name-env.json
summary_file=$raw/$name-summary.json

check_outputs() {
    local file
    for file in "$env_file" "$summary_file"; do
        [[ ! -e $file && ! -L $file ]] || fail 2 "Output already exists: $file"
    done
}

check_outputs
# The Compose project and its published ports are shared by every run name.
lock=$raw/.pilot-lock
mkdir "$lock" || fail 1 "Cannot acquire the pilot lock: $lock"
compose=(docker compose -f "$root/deploy/compose.yaml" --project-name cloudadapt)
cleanup() {
    if [[ $lab_started == yes ]]; then
        # Compose treats the finished one-off k6 container as an orphan.
        "${compose[@]}" --profile pilot down --remove-orphans ||
            printf '%s\n' 'Could not remove the pilot containers' >&2
    fi
    rmdir "$lock"
}
lab_started=no
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP
check_outputs

started_at=$(date -u '+%Y-%m-%dT%H:%M:%SZ')
services=(proxy worker1 worker2 worker3)
lab_started=yes
"${compose[@]}" --profile pilot down --remove-orphans
"${compose[@]}" up -d --build "${services[@]}"

for ((attempt = 1; attempt <= 30; attempt++)); do
    if code=$(curl --silent --output /dev/null --write-out '%{http_code}' --max-time 1 \
        http://127.0.0.1:18080/light) && [[ $code == 200 ]]; then
        break
    fi
    [[ $attempt -lt 30 ]] || fail 1 'Proxy /light did not return HTTP 200 after 30 attempts'
    sleep 1
done

k6_container=cloudadapt-k6-$name
k6_exit_code=0
"${compose[@]}" --profile pilot run --no-deps --name "$k6_container" k6 run \
    -e TARGET=http://proxy:8080 -e "RATE=$RATE" -e "WARMUP=$WARMUP" \
    -e "DURATION=$DURATION" -e "VUS=$VUS" \
    "--summary-export=/results/$name-summary.json" /scripts/pilot.js || k6_exit_code=$?

docker_info=$(docker info --format '{"server_version":{{json .ServerVersion}},"operating_system":{{json .OperatingSystem}},"ncpu":{{json .NCPU}},"mem_total_bytes":{{json .MemTotal}}}')
container_format='{"name":{{json (slice .Name 1)}},"image":{{json .Config.Image}},"status":{{json .State.Status}},"cpuset_cpus":{{json .HostConfig.CpusetCpus}}}'
containers=
separator=
invalid_lab=no
for service in "${services[@]}" "$k6_container"; do
    if [[ $service == "$k6_container" ]]; then
        container=$k6_container
    else
        container=$("${compose[@]}" ps -a -q "$service") || container=
    fi
    if [[ -z $container ]] || ! metadata=$(docker inspect --format "$container_format" "$container"); then
        printf '%s has no inspectable container\n' "$service" >&2
        invalid_lab=yes
        continue
    fi
    if [[ $service != "$k6_container" && $metadata != *',"status":"running","cpuset_cpus":'* ]]; then
        printf '%s is not running\n' "$service" >&2
        invalid_lab=yes
    fi
    if [[ $metadata == *'"cpuset_cpus":""}' ]]; then
        printf '%s has an empty cpuset_cpus\n' "$service" >&2
        invalid_lab=yes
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
[[ $SEED =~ ^(0|[1-9][0-9]*)$ ]] || seed_json=$(json_string "$SEED")
rate=${RATE#"${RATE%%[!0]*}"}
vus=${VUS#"${VUS%%[!0]*}"}
(
    set -C
    printf '{\n  "name":"%s",\n  "started_at":"%s",\n  "docker":%s,\n  "load":{"policy":%s,"seed":%s,"rate_per_s":%s,"warmup":"%s","duration":"%s","vus":%s},\n  "containers":[%s],\n  "k6_exit_code":%d\n}\n' \
        "$name" "$started_at" "$docker_info" "$(json_string "$POLICY")" "$seed_json" \
        "$rate" "$WARMUP" "$DURATION" "$vus" "$containers" "$k6_exit_code" > "$env_file"
)
[[ $k6_exit_code == 0 ]] || exit "$k6_exit_code"
[[ $invalid_lab == no ]] || exit 1
