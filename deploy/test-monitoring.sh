#!/usr/bin/env bash
# Run via make test-monitoring. Use the rendered Compose mounts and image
# defaults without starting the development stack or binding its fixed ports.
set -euo pipefail
services=$(docker compose -f deploy/docker-compose.yaml config --format json | jq '.services | {otelcol, prometheus, jaeger}')
docker run --rm --network none --entrypoint /bin/promtool \
  -v "$PWD/deploy/prometheus-alerts.yaml:/rules/prometheus-alerts.yaml:ro" \
  -v "$PWD/deploy/prometheus-alerts.test.yaml:/rules/prometheus-alerts.test.yaml:ro" \
  -w /rules "$(jq -er '.prometheus.image' <<<"$services")" \
  test rules prometheus-alerts.test.yaml

mount=$(jq -er '.otelcol.volumes[] | select(.type == "bind" and .read_only) | .source + ":" + .target + ":ro"' <<<"$services")
"${GO:-go}" run ./deploy/testdata/sli | docker run --rm -i --network none --entrypoint /bin/promtool \
  "$(jq -er '.prometheus.image' <<<"$services")" check metrics

network="gortexa-monitoring-$$-$RANDOM"
docker network create "$network" >/dev/null
jaeger=
cid=
cleanup() {
  if [[ -n "$cid" ]]; then docker stop -t 3 "$cid" >/dev/null || true; fi
  if [[ -n "$jaeger" ]]; then docker stop -t 3 "$jaeger" >/dev/null || true; fi
  docker network rm "$network" >/dev/null
}
trap cleanup EXIT
jaeger=$(docker run --rm -d --network "$network" --network-alias jaeger -p 127.0.0.1::16686 \
  "$(jq -er '.jaeger.image' <<<"$services")")
cid=$(docker run --rm -d --network "$network" -p 127.0.0.1::4317 -p 127.0.0.1::8889 \
  -v "$mount" "$(jq -er '.otelcol.image' <<<"$services")")

# Send through the actual SDK so that an instrumentation upgrade changing
# the exported series or its labels breaks this check.
GORTEXA_TEST_OTLP="$(docker port "$cid" 4317/tcp)"
export GORTEXA_TEST_OTLP
result=$("${GO:-go}" test -v -tags integration -count=1 -run '^TestCollectorRPCMetrics$' ./observability) || { echo "$result" >&2; exit 1; }
echo "$result"
trace_id=$(sed -n 's/^.*acceptance-trace=//p' <<<"$result")
[[ $trace_id =~ ^[a-f0-9]{32}$ ]]

url="http://$(docker port "$cid" 8889/tcp)/metrics"
traces="http://$(docker port "$jaeger" 16686/tcp)/api/v3/traces/$trace_id"
for attempt in {1..20}; do
  samples=$(curl --noproxy '*' -fsS --max-time 2 "$url" | grep '^rpc_server_call_duration_seconds_count{' || true)
  if [[ $samples == *'rpc_status_code="OK"'* && $samples == *'rpc_status_code="UNAVAILABLE"'* ]]; then
    echo "Collector exported both RPC status codes"
    if curl --noproxy '*' -fsS --max-time 2 "$traces" | jq -e 'any(.. | objects; .name == "gortexa.acceptance")' >/dev/null; then
      echo "Jaeger received the test span through the Collector"
      exit 0
    fi
  fi
  sleep 1
done
echo "Missing RPC series or Jaeger span" >&2
exit 1
