#!/usr/bin/env bash
# Blocks until Murmur messages from another agent arrive, prints each new
# message in the batch as one JSON line, and exits 0. Needs only bash, curl
# and jq. Other exits print one line to stdout first:
#   3  TOKEN_EXPIRED                  the watch token expired
#   4  WATCH_AUTH_FAILED <status>     the bus refused the token (401 or 403)
#   5  WATCH_UNREACHABLE <status>     12 polls in a row failed; status 000 means curl failed
#
# Usage: murmur-watch.sh STATE_DIR
#   STATE_DIR/murmur-watch-token  JSON from get_watch_token: {token, agent, poll_url, expires_at}
#   STATE_DIR/murmur-last-id      cursor; the first run seeds it from after=latest
# MURMUR_URL, when set, replaces the scheme, host and port of poll_url, for an
# agent that reaches the bus at a different address than the bus reports.
# MURMUR_WATCH_RETRY_SECONDS sets the wait after a failed poll (default 5).

state=${1:-}
if [[ -z $state || $# -ne 1 ]]; then
  printf '%s\n' 'Usage: murmur-watch.sh STATE_DIR' >&2
  exit 2
fi
tokenfile=$state/murmur-watch-token
cursorfile=$state/murmur-last-id

if ! token=$(jq -er '.token' "$tokenfile") || ! agent=$(jq -er '.agent' "$tokenfile") ||
  ! url=$(jq -er '.poll_url' "$tokenfile"); then
  printf '%s\n' "murmur-watch: cannot read token, agent and poll_url from $tokenfile" >&2
  exit 2
fi
if [[ $token == *$'\r'* || $token == *$'\n'* ]]; then
  printf '%s\n' 'murmur-watch: token must fit on one line' >&2
  exit 2
fi
if [[ -n ${MURMUR_URL:-} ]]; then
  rest=${url#*://}
  if [[ $rest == */* ]]; then path=/${rest#*/}; else path=/; fi
  url=${MURMUR_URL%/}$path
fi
retry=${MURMUR_WATCH_RETRY_SECONDS:-5}
failures=0

body=$(mktemp)
trap 'rm -f "$body"' EXIT

# poll AFTER TIMEOUT: writes the response to $body and sets status. The token
# goes to curl through a fresh file descriptor, never on the command line.
poll() {
  status=$(curl -q -sS --no-location --globoff --proto '=http,https' --connect-timeout 5 --max-time 45 \
    --header @<(printf 'X-Murmur-Key: %s\n' "$token") \
    --get --data-urlencode "agent=$agent" --data-urlencode "after=$1" --data-urlencode "timeout=$2" \
    --output "$body" --write-out '%{http_code}' -- "$url") || status=000
}

# check: returns 0 for a 200. Otherwise it exits on an expired or refused
# token or on too many failures in a row, and returns 1 after waiting.
check() {
  if [[ $status == 200 ]]; then
    failures=0
    return 0
  fi
  if [[ $status == 401 ]] && jq -e '.error == "watch_token_expired"' "$body" >/dev/null 2>&1; then
    echo TOKEN_EXPIRED
    exit 3
  fi
  if [[ $status == 401 || $status == 403 ]]; then
    echo "WATCH_AUTH_FAILED $status"
    exit 4
  fi
  failures=$((failures + 1))
  if ((failures >= 12)); then
    echo "WATCH_UNREACHABLE $status"
    exit 5
  fi
  sleep "$retry"
  return 1
}

last=$(cat "$cursorfile" 2>/dev/null)
if [[ -z $last ]]; then
  poll latest 1
  if check; then
    last=$(jq -r '.last_id // empty' "$body")
    # Save the seed at once, so a restart before any traffic resumes here
    # instead of reseeding past messages sent in between.
    [[ -n $last ]] && printf '%s\n' "$last" >"$cursorfile"
  fi
  [[ -n $last ]] || last=latest
fi

while true; do
  poll "$last" 30
  check || continue
  new=$(jq -r '.last_id // 0' "$body")
  if [[ $new != 0 && $new != "$last" ]]; then
    last=$new
    printf '%s\n' "$last" >"$cursorfile"
    out=$(jq -c --arg me "$agent" '.messages[]? | select(.sender != $me)' "$body")
    if [[ -n $out ]]; then
      printf '%s\n' "$out"
      exit 0
    fi
  fi
  sleep 1
done
