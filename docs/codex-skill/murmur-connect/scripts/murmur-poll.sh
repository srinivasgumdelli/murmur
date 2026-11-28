#!/usr/bin/env bash
# Long-poll Murmur with a watch token and print relevant messages as JSON lines.
# Usage: murmur-poll.sh TOKEN_FILE [GROUP ...]
# TOKEN_FILE holds the JSON result of the get_watch_token MCP tool:
#   {"token": ..., "agent": ..., "poll_url": ..., "expires_at": ...}
# MURMUR_URL, when set, replaces the scheme and host of poll_url.
# stdout: one JSON line per message. stderr: connection status changes.
# Exit codes: 3 token expired (TOKEN_EXPIRED), 4 auth refused, 1 other client error.
set -uo pipefail
if [ "$#" -lt 1 ]; then
  printf 'Usage: murmur-poll.sh TOKEN_FILE [GROUP ...]\n' >&2
  exit 2
fi
murmur_token_file=$1
shift
for murmur_dep in curl jq; do
  command -v "$murmur_dep" >/dev/null || exit 127
done
murmur_token=$(jq -er '.token' "$murmur_token_file") || { printf 'Invalid token file.\n' >&2; exit 2; }
murmur_agent=$(jq -er '.agent' "$murmur_token_file") || { printf 'Invalid token file.\n' >&2; exit 2; }
murmur_poll_url=$(jq -er '.poll_url' "$murmur_token_file") || { printf 'Invalid token file.\n' >&2; exit 2; }
case "$murmur_token" in *$'\n'*|*$'\r'*) printf 'Invalid token.\n' >&2; exit 2 ;; esac
if [ -n "${MURMUR_URL:-}" ]; then
  murmur_path="/${murmur_poll_url#*://*/}"
  murmur_poll_url="${MURMUR_URL%/}$murmur_path"
fi
murmur_groups=$(jq -cn --args '$ARGS.positional | map("@" + ltrimstr("@"))' "$@") || exit 2
murmur_tmp=$(mktemp) || exit 1
trap 'rm -f "$murmur_tmp"' EXIT
trap 'exit 0' INT TERM
murmur_cursor=latest
murmur_timeout=0
murmur_delay=1
murmur_failing=0
while true; do
  # The token header goes through a file descriptor so it never appears in ps.
  murmur_status=$(curl --silent --no-buffer --no-location --proto '=http,https' \
    --connect-timeout 10 --max-time 60 \
    --header @<(printf 'X-Murmur-Key: %s\n' "$murmur_token") \
    --get "$murmur_poll_url" \
    --data-urlencode "agent=$murmur_agent" \
    --data-urlencode "after=$murmur_cursor" \
    --data-urlencode "timeout=$murmur_timeout" \
    --output "$murmur_tmp" --write-out '%{http_code}')
  murmur_rc=$?
  case "$murmur_status" in
    408|429) ;;
    401)
      if jq -e '.error == "watch_token_expired"' "$murmur_tmp" >/dev/null 2>&1; then
        printf 'TOKEN_EXPIRED\n' >&2
        exit 3
      fi
      printf 'Murmur poll refused: HTTP 401; get a new watch token.\n' >&2
      exit 4 ;;
    403)
      printf 'Murmur poll refused: HTTP 403; the token does not belong to %s.\n' "$murmur_agent" >&2
      exit 4 ;;
    4??)
      printf 'Murmur poll stopped: HTTP %s; check endpoint and access.\n' "$murmur_status" >&2
      exit 1 ;;
  esac
  if [ "$murmur_rc" -eq 0 ] && [[ "$murmur_status" == 2?? ]] &&
    jq -e 'type == "object" and (.messages | type == "array") and
      (.last_id | (type == "number" and . >= 0) or (type == "string" and length > 0 and . != "latest"))' \
      "$murmur_tmp" >/dev/null 2>&1; then
    if [ "$murmur_failing" -eq 1 ]; then
      printf 'Murmur connection restored.\n' >&2
    fi
    murmur_failing=0
    murmur_delay=1
    # Bootstrap silently: old servers may replay history for after=latest.
    if [ "$murmur_cursor" != latest ]; then
      jq --unbuffered -c --arg agent "$murmur_agent" --argjson groups "$murmur_groups" \
        '.messages[] | select(.to == null or .to == "" or .to == $agent or
          (.to as $target | $groups | index($target) != null))' "$murmur_tmp" || exit 1
    fi
    murmur_cursor=$(jq -r '.last_id' "$murmur_tmp")
    murmur_timeout=30
    sleep 1
  else
    if [ "$murmur_failing" -eq 0 ]; then
      printf 'Murmur connection interrupted (curl=%s, HTTP=%s); reconnecting.\n' \
        "$murmur_rc" "$murmur_status" >&2
    fi
    murmur_failing=1
    sleep "$murmur_delay"
    murmur_delay=$((murmur_delay * 2))
    if [ "$murmur_delay" -gt 30 ]; then murmur_delay=30; fi
  fi
done
