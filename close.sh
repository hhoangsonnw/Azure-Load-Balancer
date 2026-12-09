#!/usr/bin/env bash
# Close what `make ui` and/or `make lab` started.
# Usage: ./close.sh [lab|ui|both]   (no argument: asks)
set -u
cd "$(dirname "$0")"

PORT="${LABUI_PORT:-18090}"

close_ui() {
  local pids
  pids="$(lsof -ti "tcp:${PORT}" -sTCP:LISTEN 2>/dev/null || true)"
  if [ -z "$pids" ]; then
    echo "lab UI not running"
    return 0
  fi
  echo "stopping lab UI on port ${PORT} (pid ${pids//$'\n'/ })"
  kill $pids 2>/dev/null || true
  for _ in 1 2 3 4 5; do
    lsof -ti "tcp:${PORT}" -sTCP:LISTEN >/dev/null 2>&1 || return 0
    sleep 1
  done
  echo "UI still listening: stop it by hand (Ctrl-C in its terminal)"
  return 1
}

close_lab() {
  # '*' covers the monitoring and pilot profiles (Prometheus, Grafana, k6).
  # Same lock as `make lab-down`.
  echo "stopping lab containers"
  bash -c 'source experiments/lab-lock.sh && hold_lab "close.sh" docker compose -f deploy/compose.yaml --profile "*" down --remove-orphans'
}

choice="${1:-}"
if [ -z "$choice" ]; then
  [ -t 0 ] || { echo "usage: $0 [lab|ui|both]"; exit 2; }
  echo "What do you want to close?"
  echo "  1) lab   (proxy, workers, Prometheus, Grafana)"
  echo "  2) ui    (the lab page)"
  echo "  3) both"
  read -r -p "Choose 1/2/3: " choice
fi

status=0
case "$choice" in
  1|lab)  close_lab || status=$? ;;
  2|ui)   close_ui  || status=$? ;;
  3|both) close_ui  || status=$?   # page first so it cannot act while the lab goes down
          close_lab || status=$? ;;
  *)      echo "unknown choice: $choice (use lab, ui or both)"; exit 2 ;;
esac

echo "remaining cloudadapt containers:"
docker ps --filter name=cloudadapt --format '  {{.Names}}' | grep . || echo "  none"
exit $status
