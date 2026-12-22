#!/usr/bin/env bash
# Run via make test-monitoring. Use the rendered Compose mounts and image
# defaults without starting the development stack or binding its fixed ports.
set -euo pipefail
services=$(docker compose -f deploy/docker-compose.yaml config --format json | jq '.services | {otelcol, prometheus}')
docker run --rm --network none --entrypoint /bin/promtool \
  -v "$PWD/deploy/prometheus-alerts.yaml:/rules/prometheus-alerts.yaml:ro" \
  -v "$PWD/deploy/prometheus-alerts.test.yaml:/rules/prometheus-alerts.test.yaml:ro" \
  -w /rules "$(jq -er '.prometheus.image' <<<"$services")" \
  test rules prometheus-alerts.test.yaml

mount=$(jq -er '.otelcol.volumes[] | select(.type == "bind" and .read_only) | .source + ":" + .target + ":ro"' <<<"$services")
cid=$(docker run --rm -d -p 127.0.0.1::4317 -p 127.0.0.1::8889 \
  --add-host jaeger:127.0.0.1 -v "$mount" "$(jq -er '.otelcol.image' <<<"$services")")
trap 'docker stop -t 3 "$cid" >/dev/null' EXIT

# Send through the actual SDK so that an instrumentation upgrade changing
# the exported series or its labels breaks this check.
GORTEXA_TEST_OTLP="$(docker port "$cid" 4317/tcp)"
export GORTEXA_TEST_OTLP
"${GO:-go}" test -tags integration -count=1 -run '^TestCollectorRPCMetrics$' ./observability

url="http://$(docker port "$cid" 8889/tcp)/metrics"
for attempt in {1..15}; do
  samples=$(curl --noproxy '*' -fsS --max-time 2 "$url" | grep '^rpc_server_call_duration_seconds_count{' || true)
  if [[ $samples == *'rpc_status_code="OK"'* && $samples == *'rpc_status_code="UNAVAILABLE"'* ]]; then
    echo "Collector exported both RPC status codes"
    exit 0
  fi
  sleep 1
done
echo "Collector did not expose the RPC series and labels required by ErrorBudgetFastBurn" >&2
exit 1
