/usr/bin/zsh -s <<'DEPLOY'
source /home/laisky/.zshrc >/dev/null 2>&1 || exit $?
set -eu
cd /home/laisky/repo/VPS

# Compose interpolates the whole project before selecting oneapi. Use the
# existing host manifest when present, not only One API's own secret file.
# New canonical-token deployments resolve once for both preflight and recreate.
if [[ -f configs/b1/env-files.txt ]]; then
  [[ -x ./scripts/vps-compose ]] || { echo 'Missing guarded VPS launcher' >&2; exit 1; }
  if [[ -f configs/b1/one-api/edge.env ]]; then
    runner=(env -u EDGE_TOKEN ./scripts/vps-compose b1 exec-with-env /bin/bash -s -- resolved)
  else
    # Existing manifest-aware checkout supports old HTTPS without a new mode.
    runner=(env -u EDGE_TOKEN /bin/bash -s -- managed-legacy)
  fi
else
  refs=(--env-file=configs/b1/one-api/credentials.env)
  if [[ -f configs/b1/one-api/edge.env ]]; then
    refs+=(--env-file=configs/b1/one-api/edge.env)
  fi
  runner=(env -u EDGE_TOKEN op run "${refs[@]}" -- /bin/bash -s -- direct)
fi
"${runner[@]}" <<'OTLP'
set +x
set -eu -o pipefail

mode=$1
# The native amd64 build produces an immutable manifest/index digest.
# Never deploy a mutable tag from another concurrently finishing build.
if [[ ! "${ONEAPI_IMAGE:-}" =~ ^ppcelery/one-api@sha256:[0-9a-f]{64}$ ||
      ! "${ONEAPI_RELEASE_REVISION:-}" =~ ^[0-9a-f]{40}$ ||
      ! -r compose/overlays/b1/one-api-image.yml ]]; then
  echo 'one-api deployment blocked: missing immutable release identity' >&2
  exit 1
fi
case "$mode" in
  resolved) compose=(docker compose --compatibility --project-directory . -p vps -f compose/b1.yml) ;;
  managed-legacy) compose=(./scripts/vps-compose b1 --compatibility) ;;
  direct) compose=(docker compose --compatibility --project-directory . -p vps) ;;
  *) exit 1 ;;
esac
if [[ -f configs/b1/one-api/edge.env ]]; then
  [[ -n "${EDGE_TOKEN:-}" ]] || { echo 'Missing resolved edge token' >&2; exit 1; }
else
  unset EDGE_TOKEN
  compose+=(--env-file /opt/configs/observability/.env)
fi
if [[ "$mode" == direct ]]; then compose+=(-f compose/b1.yml); fi
compose+=(-f compose/overlays/b1/one-api.yml -f compose/overlays/b1/one-api-image.yml)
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
    --arg ca "$ca" --arg target "$ca_target" --arg image "$ONEAPI_IMAGE" '
    .name as $project | (.networks // {}) as $networks |
    .services.oneapi | select(.image == $image) |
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
          ((.network_mode // "") == "") and
          ([(.networks // {"default":null} | keys[]) as $key |
            ($networks[$key].name // ($project + "_" + $key))] |
            index("vps_default") != null) and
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
  [[ "$mode" != managed-legacy ]] || preflight_failed
  # Require a unique running alias owner on the candidate private network.
  running_ids=$(docker ps --filter network=vps_default --quiet 2>/dev/null) || preflight_failed
  [[ -n "$running_ids" ]] || preflight_failed
  mapfile -t network_containers <<< "$running_ids"
  private_ip=$(docker inspect "${network_containers[@]}" 2>/dev/null |
    jq -er '[.[] | select(.State.Running and
      (.NetworkSettings.Networks.vps_default.Aliases // [] | index("observability-edge")))] |
      select(length == 1) | .[0] |
      select(.Name == "/observability-qualification-edge-1" and
      .Config.Labels["com.docker.compose.project"] == "observability-qualification" and
      .Config.Labels["com.docker.compose.service"] == "edge") |
      .NetworkSettings.Networks.vps_default.IPAddress |
      select(test("^172[.]19[.][0-9]{1,3}[.][0-9]{1,3}$"))' 2>/dev/null) || preflight_failed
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
docker pull "$ONEAPI_IMAGE"
# Check the locally resolved manifest/index, actual platform and OCI source
# revision. The inspected immutable reference is the same one Compose uses.
if ! docker image inspect "$ONEAPI_IMAGE" 2>/dev/null |
  jq -e --arg image "$ONEAPI_IMAGE" --arg revision "$ONEAPI_RELEASE_REVISION" '
    length == 1 and (.[0] |
      .Architecture == "amd64" and .Os == "linux" and
      (.Id | test("^sha256:[0-9a-f]{64}$")) and
      (.RepoDigests | index($image) != null) and
      .Config.Labels["org.opencontainers.image.revision"] == $revision)
  ' >/dev/null 2>&1; then
  echo 'one-api deployment blocked: pulled image identity mismatch' >&2
  exit 1
fi
# Keep the validated token even if the dotenv changes between config and up.
EDGE_TOKEN="$token" "${compose[@]}" up -d --no-deps --force-recreate --timeout 420 --pull never oneapi
OTLP
DEPLOY
