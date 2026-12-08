#!/bin/bash
set -eu
export LC_ALL=C

fail() { printf '%s\n' "$*" >&2; exit "${2:-2}"; }
if [[ ${2-} == pb24 ]]; then
    prefix=$1
    shift 2
    root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
    exec python3 "$root/experiments/analysis/pb24.py" climb "$prefix" "$@"
fi
[[ $# == 2 && $1 =~ ^[a-z0-9][a-z0-9-]*$ && ( $2 == three || $2 == two ) ]] ||
    fail 'Usage: experiments/climb.sh <prefix> <three|two> or <prefix> pb24 --help'

prefix=$1
mode=$2
root=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)
source "$root/experiments/lab-lock.sh"
hold_lab climb "$BASH" "$root/experiments/climb.sh" "$@"
pilot=${PILOT_COMMAND:-$root/experiments/pilot.sh}
results=$root/results/pilot
log=$results/$prefix-climb.log
csv=$results/runs.csv
if [[ -e $log || -L $log ]]; then fail "Climb log already exists: $log"; fi
mkdir -p "$results"
if ! (set -C; : > "$log") 2>/dev/null; then fail "Cannot create climb log: $log" 1; fi

if [[ $mode == three ]]; then
    proxy_config=config/proxy.compose.json
else
    proxy_config=config/proxy.two-workers.json
fi

emit() {
    printf '%s\n' "$*" | tee -a "$log"
}

emit 'Pass criterion: run_valid=true, successes >= 10000, and successes*100 >= attempts*99.'
emit "prefix=$prefix mode=$mode proxy_config=$proxy_config"
rate=100
sustainable=none
while :; do
    duration_seconds=$(( (10500 + rate - 1) / rate ))
    (( duration_seconds < 60 )) && duration_seconds=60
    duration_seconds=$(( ((duration_seconds + 9) / 10) * 10 ))
    duration=${duration_seconds}s
    name=$prefix-$rate

    # Never accept an old folder or CSV row as the result of this step.
    if [[ -e $results/$name || -L $results/$name ]]; then
        fail "Refusing existing run folder: $results/$name" 1
    fi
    existing=$(python3 - "$csv" "$name" <<'PY'
import csv, os, sys
path, run_id = sys.argv[1:]
if not os.path.exists(path):
    print(0)
else:
    with open(path, newline="", encoding="utf-8") as source:
        print(sum(1 for row in csv.DictReader(source) if row.get("run_id") == run_id))
PY
    ) || fail 'Could not inspect pilot CSV before run' 1
    [[ $existing == 0 ]] || fail "Refusing existing CSV row for $name" 1

    if RESULTS=results/pilot TARGET=http://proxy:8080 MIX=light WEAK=none WARMUP=30s \
        POLICY=rr SEED=1 VUS=50 FAULTS= PROXY_CONFIG=$proxy_config \
        WORKER_CONFIG=config/worker.json ASSIGNMENT_LOG=false SCENARIO=$prefix \
        RATE=$rate DURATION=$duration "$pilot" "$name"; then
        pilot_status=0
    else
        pilot_status=$?
    fi
    case $pilot_status in
        129|130|143) exit "$pilot_status" ;;
    esac

    if ! row=$(python3 - "$csv" "$name" <<'PY'
import csv, os, sys
path, run_id = sys.argv[1:]
if not os.path.exists(path):
    sys.exit(3)
with open(path, newline="", encoding="utf-8") as source:
    matches = [row for row in csv.DictReader(source) if row.get("run_id") == run_id]
if len(matches) != 1:
    sys.exit(3)
row = matches[0]
for field in ("run_valid", "successes", "attempts", "invalid_reason"):
    value = row.get(field, "") or ""
    print(value.replace("\t", " ").replace("\r", " ").replace("\n", " "))
PY
    ); then
        fail "No unique CSV row for $name after pilot returned" 1
    fi
    run_valid=$(printf '%s\n' "$row" | sed -n '1p')
    successes=$(printf '%s\n' "$row" | sed -n '2p')
    attempts=$(printf '%s\n' "$row" | sed -n '3p')
    invalid_reason=$(printf '%s\n' "$row" | sed -n '4p')
    if [[ $run_valid == true && ( ! $successes =~ ^[0-9]+$ || ! $attempts =~ ^[0-9]+$ ) ]]; then
        fail "Valid run $name has non-numeric attempts or successes" 1
    fi
    numeric=no
    if [[ $successes =~ ^[0-9]+$ && $attempts =~ ^[0-9]+$ ]]; then numeric=yes; fi
    passes=no
    labels=()
    if [[ $run_valid != true ]]; then labels+=("invalid_reason=$invalid_reason"); fi
    if [[ $numeric == yes ]]; then
        (( successes >= 10000 )) || labels+=("successes below 10000")
        (( successes * 100 >= attempts * 99 && attempts > 0 )) || labels+=("success share below 99%")
        if [[ $run_valid == true && $successes -ge 10000 && $attempts -gt 0 ]] &&
            (( successes * 100 >= attempts * 99 )); then
            passes=yes
        fi
    else
        [[ $run_valid == true ]] || labels+=("successes/attempts not numeric")
    fi
    if [[ $passes == yes ]]; then
        line="run_id=$name rate=$rate duration=$duration run_valid=$run_valid successes=$successes attempts=$attempts PASS"
        sustainable=$rate
    else
        label_text=$(IFS='; '; printf '%s' "${labels[*]}")
        line="run_id=$name rate=$rate duration=$duration run_valid=$run_valid successes=$successes attempts=$attempts FAIL: $label_text"
    fi
    emit "$line"
    if [[ $passes == no ]]; then break; fi
    rate=$((rate + 100))
done
emit "sustainable_rate=$sustainable"
