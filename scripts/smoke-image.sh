#!/usr/bin/env bash
set -euo pipefail

image=$1
root=$(cd "$(dirname "$0")/.." && pwd)
container="health-relay-smoke-$$"
volume="${container}-data"
upload_token="test-ingest-token"
read_token="test-read-token"

cleanup() {
  status=$?
  if (( status != 0 )); then docker logs "$container" >&2 || true; fi
  docker rm --force "$container" >/dev/null 2>&1 || true
  docker volume rm "$volume" >/dev/null 2>&1 || true
}
trap cleanup EXIT

start() {
  docker run -d --name "$container" -p 127.0.0.1::8080 \
    -v "$volume:/data" -e "INGEST_TOKEN=$upload_token" -e "READ_TOKEN=$read_token" "$image" >/dev/null
  port=$(docker port "$container" 8080/tcp | cut -d : -f 2)
  url="http://127.0.0.1:$port"
  for _ in {1..30}; do
    if curl --silent --fail --max-time 2 "$url/healthz"; then return; fi
    sleep 1
  done
  return 1
}

start
test "$(curl --silent --output /dev/null --write-out '%{http_code}' "$url/activities.json")" = "401"
curl --silent --show-error --fail --max-time 15 "$url/ingest" \
  -H "Authorization: Bearer $upload_token" -H 'Content-Type: application/json' \
  --data-binary "@$root/testdata/workouts.json"

docker rm --force "$container" >/dev/null
start
for _ in {1..30}; do
  if curl --silent --show-error --fail --max-time 15 "$url/activities.json" \
    -H "Authorization: Bearer $read_token" |
    jq -e '(.activities | length == 1 and (.[0].id | test("^activity-[0-9a-f]{32}$")) and .[0].date == "2026-03-04" and .[0].dayOrder == 1 and (.[0].route | length == 2))'; then
    exit 0
  fi
  sleep 1
done
exit 1
