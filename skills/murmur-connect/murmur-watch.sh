#!/usr/bin/env bash
# Blocks until a Murmur message from another agent arrives, prints it as one
# JSON line, and exits 0. Exits 3 after printing TOKEN_EXPIRED when the watch
# token has expired. Needs only bash, curl and jq.
#
# Usage: murmur-watch.sh STATE_DIR
#   STATE_DIR/murmur-watch-token  JSON from get_watch_token: {token, agent, poll_url, expires_at}
#   STATE_DIR/murmur-last-id      cursor; the first run seeds it from after=latest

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

last=$(cat "$cursorfile" 2>/dev/null)
if [[ -z $last ]]; then
  poll latest 1
  if [[ $status == 200 ]]; then
    last=$(jq -r '.last_id // empty' "$body")
  fi
  if [[ $status == 401 ]] && jq -e '.error == "watch_token_expired"' "$body" >/dev/null 2>&1; then
    echo TOKEN_EXPIRED
    exit 3
  fi
  [[ -n $last ]] || last=latest
fi

while true; do
  poll "$last" 30
  case $status in
    200)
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
      ;;
    401)
      if jq -e '.error == "watch_token_expired"' "$body" >/dev/null 2>&1; then
        echo TOKEN_EXPIRED
        exit 3
      fi
      sleep 5
      ;;
    *) sleep 5 ;;
  esac
done
