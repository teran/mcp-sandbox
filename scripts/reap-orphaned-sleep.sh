#!/usr/bin/env bash
# reap-orphaned-sleep.sh — one-shot manual cleanup of orphaned keep-alive
# `sleep 2147483647` processes left behind by older mcp-sandbox generations
# (FEEDBACK: orphaned keep-alives reparented to launchd, PID 1).
#
# Safe by construction: it targets ONLY processes whose PPID == 1 (reparented
# to launchd — i.e. their mcp-sandbox parent is already dead), owned by the
# current user, matching the sandbox-exec keep-alive argv. Live sessions of a
# running mcp-sandbox always have a live parent (PPID != 1) and are never
# touched. Requires macOS (BSD ps).
#
# Usage:
#   scripts/reap-orphaned-sleep.sh            # dry-run: list candidates only
#   scripts/reap-orphaned-sleep.sh --apply    # actually SIGTERM -> SIGKILL them
set -euo pipefail

APPLY=0
[[ "${1:-}" == "--apply" ]] && APPLY=1

# pid,ppid,user,command — the user is the 3rd column; command (which contains
# spaces) is matched by regex over the whole line.
mapfile -t PIDS < <(ps -axo pid=,ppid=,user=,command= | \
  awk -v u="$USER" '$2==1 && $3==u && /sleep 2147483647/ {print $1}')

if [[ ${#PIDS[@]} -eq 0 ]]; then
  echo "No orphaned mcp-sandbox keep-alive processes found."
  exit 0
fi

echo "Found ${#PIDS[@]} orphaned keep-alive process(es):"
ps -o pid=,ppid=,command= -p "$(IFS=,; echo "${PIDS[*]}")" || true

if [[ $APPLY -eq 1 ]]; then
  kill -TERM "${PIDS[@]}" 2>/dev/null || true
  sleep 1
  kill -KILL "${PIDS[@]}" 2>/dev/null || true
  echo "Killed."
else
  echo "Dry run — re-run with --apply to kill them."
fi
