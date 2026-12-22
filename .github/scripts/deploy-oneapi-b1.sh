/usr/bin/zsh -s <<'DEPLOY'
source /home/laisky/.zshrc >/dev/null 2>&1 || exit $?
set -eu
cd /home/laisky/repo/VPS

# Use the canonical vault reference when present; keep legacy dotenv support
# for independently deployed VPS and application revisions.
refs=(--env-file=one-api/b1.env)
if [[ -f observability/b1-edge.env ]]; then
  refs+=(--env-file=observability/b1-edge.env)
fi
env -u EDGE_TOKEN op run "${refs[@]}" -- /bin/bash -s <<'OTLP'
set +x
set -eu -o pipefail

compose=(docker compose --compatibility)
if [[ -f observability/b1-edge.env ]]; then
  [[ -n "${EDGE_TOKEN:-}" ]] || { echo 'Missing resolved edge token' >&2; exit 1; }
else
  unset EDGE_TOKEN
  compose+=(--env-file /opt/configs/observability/.env)
fi
compose+=(-f b1-docker-compose.yml -f observability/one-api.override.yml)
edge=b1.snake-carp.ts.net
port=14319
ip=100.122.41.16
ca=/opt/configs/observability/secrets/ca.crt
ca_target=/run/observability/ca.crt
https_url="https://$edge:$port"
http_host=observability-edge
http_port=4319
http_url="http://$http_host:$http_port"

preflight_failed() {
  echo 'one-api deployment blocked: OTLP authentication preflight failed' >&2
  exit 1
}

# Inspect the actual candidate service, not an independently parsed dotenv.
# Compose can print secrets in its rendered model; keep it in the pipe only.
candidate=$("${compose[@]}" config --format json oneapi 2>/dev/null |
  jq -er --arg https "$https_url" --arg http "$http_url" --arg host "$edge" --arg ip "$ip" \
    --arg ca "$ca" --arg target "$ca_target" '
    .services.oneapi |
    select(.environment | keys | all(
      (startswith("OTEL_EXPORTER_OTLP_") | not)
      or IN("OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_INSECURE",
            "OTEL_EXPORTER_OTLP_CERTIFICATE", "OTEL_EXPORTER_OTLP_HEADERS")
    )) |
    (if .environment.OTEL_EXPORTER_OTLP_ENDPOINT == $https and
        .environment.OTEL_EXPORTER_OTLP_INSECURE == "false" and
        .environment.OTEL_EXPORTER_OTLP_CERTIFICATE == $target and
        ([.extra_hosts[]? | select(startswith($host + "="))] == [$host + "=" + $ip]) and
        any(.volumes[]?; .type == "bind" and .source == $ca and
            .target == $target and .read_only == true)
     then "https"
     elif .environment.OTEL_EXPORTER_OTLP_ENDPOINT == $http and
          .environment.OTEL_EXPORTER_OTLP_INSECURE == "true" and
          (.environment | has("OTEL_EXPORTER_OTLP_CERTIFICATE") | not) and
          ([.extra_hosts[]? | select(startswith("observability-edge="))] | length == 0) and
          (any(.volumes[]?; .target == $target) | not)
     then "http"
     else empty end) as $transport |
    [$transport, (.environment.OTEL_EXPORTER_OTLP_HEADERS |
      capture("^Authorization=Bearer%20(?<token>[A-Za-z0-9._~-]+)$").token)] | @tsv
  ' 2>/dev/null) || preflight_failed
IFS=$'\t' read -r transport token <<< "$candidate"
[[ -n "$token" ]] || preflight_failed

# No redirect, proxy, body recording or credential in curl argv. Both
# listeners authenticate before admitting telemetry.
probe=(curl --disable --silent --noproxy '*' --max-time 5
  --output /dev/null --write-out '%{http_code}' --request POST --header 'Content-Length: 0')
if [[ "$transport" == https ]]; then
  probe+=(--cacert "$ca" --resolve "$edge:$port:$ip" "$https_url/v1/metrics")
elif [[ "$transport" == http ]]; then
  # Resolve the exact running Compose edge's private-network alias.
  private_ip=$(docker inspect observability-qualification-edge-1 2>/dev/null |
    jq -er '.[0] | select(.State.Running and
      .Config.Labels["com.docker.compose.project"] == "observability-qualification" and
      .Config.Labels["com.docker.compose.service"] == "edge") |
      .NetworkSettings.Networks.vps_default |
      select(.Aliases | index("observability-edge")) |
      .IPAddress | select(test("^172[.]19[.][0-9]{1,3}[.][0-9]{1,3}$"))' 2>/dev/null) || preflight_failed
  probe+=(--resolve "$http_host:$http_port:$private_ip" "$http_url/v1/metrics")
else
  preflight_failed
fi
status=$("${probe[@]}") || preflight_failed
[[ "$status" == 401 ]] || preflight_failed
status=$(printf 'Authorization: Bearer %s\n' "$token" |
  "${probe[@]}" --header @-) || preflight_failed
[[ "$status" == 415 ]] || preflight_failed

echo 'OTLP authentication preflight passed'
docker pull ppcelery/one-api:latest
# Keep the validated token even if the dotenv changes between config and up.
EDGE_TOKEN="$token" "${compose[@]}" up -d --no-deps --force-recreate --timeout 420 oneapi
OTLP
DEPLOY
