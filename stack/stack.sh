#!/usr/bin/env bash
# Manage the development stack. Usage: stack.sh up|down|reset|logs|ps|run
# `run CMD...` runs a command in the tools container, which has Go and every
# engine's client tools and sits on the stack's network.
# SIPHON_ENGINE=podman selects podman; docker is the default.
# SIPHON_STACK names the compose project, so two checkouts can each run one.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"
engine="${SIPHON_ENGINE:-docker}"

compose() {
  "$engine" compose -f "$root/stack/compose.yml" "$@"
}

case "${1:-}" in
  up)
    compose --profile tools build
    compose up -d --wait
    compose ps
    ;;
  down) compose --profile tools down ;;
  reset) compose --profile tools down -v ;;
  logs) compose logs -f --tail=100 ;;
  ps) compose ps ;;
  run)
    shift
    tty=()
    [[ -t 0 ]] || tty=(-T)
    compose --profile tools run --rm ${tty[@]+"${tty[@]}"} tools "$@"
    ;;
  *)
    echo "usage: $0 up|down|reset|logs|ps|run" >&2
    exit 2
    ;;
esac
