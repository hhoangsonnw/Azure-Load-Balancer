#!/bin/bash
set -eu
export LC_ALL=C

fail() { printf '%s\n' "$*" >&2; exit 2; }
[[ $# == 1 && $1 =~ ^[a-z0-9][a-z0-9-]*$ ]] || fail 'Usage: experiments/benchmark.sh <prefix> ([a-z0-9][a-z0-9-]*)'
[[ ${RATE-} =~ ^0*[1-9][0-9]*$ ]] || fail 'RATE must be a positive integer'
[[ ${VUS-} =~ ^0*[1-9][0-9]*$ ]] || fail 'VUS must be a positive integer'
[[ ${DURATION-} =~ ^0*[1-9][0-9]*s$ ]] || fail 'DURATION must be a positive whole number of seconds (e.g. 60s)'
SEED=${SEED:-1}
[[ $SEED =~ ^(0|[1-9][0-9]*)$ ]] || fail 'SEED must be 0 or a positive decimal integer without leading zeros'
SCENARIO=${SCENARIO:-benchmark}
export SEED SCENARIO MIX=e04 TARGET=http://proxy:8080 WEAK=none WARMUP=30s HIGH_RATE= FAULTS=

root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
source "$root/experiments/lab-lock.sh"
# Keep the caller's Bash version for the seeded RANDOM sequence.
hold_lab benchmark "$BASH" "$root/experiments/benchmark.sh" "$@"
pilot=${PILOT_COMMAND:-$root/experiments/pilot.sh}
policies=(rr wrr lr lrt p2c halb)
RANDOM=$SEED
for ((i = ${#policies[@]} - 1; i > 0; i--)); do
    j=$((RANDOM % (i + 1)))
    swap=${policies[i]}
    policies[i]=${policies[j]}
    policies[j]=$swap
done
printf 'Benchmark order (seed %s): %s\n' "$SEED" "${policies[*]}"

failed=()
interrupted=0
trap 'interrupted=130' INT
trap 'interrupted=143' TERM
trap 'interrupted=129' HUP
for policy in "${policies[@]}"; do
    printf '\nRunning %s with policy %s\n' "$1-$policy" "$policy"
    if POLICY=$policy SEED=$SEED "$pilot" "$1-$policy"; then
        status=0
    else
        status=$?
    fi
    if ((interrupted)); then exit "$interrupted"; fi
    if ((status != 0)); then
        if [[ $status == 129 || $status == 130 || $status == 143 ]]; then exit "$status"; fi
        failed+=("$policy")
    fi
done
if ((${#failed[@]})); then
    printf 'Failed policies: %s\n' "${failed[*]}" >&2
    exit 1
fi
printf 'All six policy runs completed.\n'
