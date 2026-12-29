#!/usr/bin/env bash
# Builds both images with throw-away keys and runs them together: a device with a
# fake Supervisor, the service, and an operator with the real ssh program. Takes
# about three minutes, as the app keeps its normal times here.
set -euo pipefail
cd "$(dirname "$0")/.."

name=lifeline-test-$$
tmp="$(mktemp -d)"
clean_up() {
  local code=$?
  if [[ $code -ne 0 ]]; then
    for container in app service; do docker logs "$name-$container" 2>&1 | tail -20; done
  fi
  docker rm -fv "$name"-{app,service,supervisor,operator} >/dev/null 2>&1 || true
  docker volume rm "$name-run" "$name-data" >/dev/null 2>&1 || true
  docker network rm "$name" >/dev/null 2>&1 || true
  docker image rm "$name-app" "$name-service" >/dev/null 2>&1 || true
  rm -rf "$tmp"
}
trap clean_up EXIT
step() { echo "== $*"; }
fail() { echo "FAILED: $*" >&2; exit 1; }

step "An image without keys can't be built"
mkdir "$tmp/empty" "$tmp/trust" "$tmp/bin" "$tmp/tls"
echo "# nothing" | tee "$tmp/empty/operators" >"$tmp/empty/servers"
for image in app server; do
  if docker build --progress plain --build-context trust="$tmp/empty" --build-arg VERSION=0.0.1 -f "images/$image.Dockerfile" . >"$tmp/out" 2>&1; then
    fail "$image was built"
  fi
  grep -q "has no entry yet" "$tmp/out" || fail "$image failed for another reason: $(<"$tmp/out")"
done

step "Build"
ssh-keygen -q -t ed25519 -N "" -C test-operator -f "$tmp/operator"
cp "$tmp/operator.pub" "$tmp/trust/operators"
echo "https://service:8443" >"$tmp/trust/servers"
docker build -q --build-context trust="$tmp/trust" --build-arg VERSION=0.0.1 -f images/app.Dockerfile -t "$name-app" . >/dev/null
docker build -q --build-context trust="$tmp/trust" -f images/server.Dockerfile -t "$name-service" . >/dev/null
docker image ls --format '{{.Repository}} {{.Size}}' | grep "^$name"
(
  cd src
  export CGO_ENABLED=0 GOOS=linux
  GOARCH="$(docker version --format '{{.Server.Arch}}')"
  export GOARCH
  go build -o "$tmp/bin/" ./integration/fakesupervisor ./cmd/lifeline
)
(cd "$tmp/tls" && go run "$(go env GOROOT)/src/crypto/tls/generate_cert.go" --ca --host service --ecdsa-curve P256 2>/dev/null)
chmod 755 "$tmp" "$tmp/tls"
chmod 644 "$tmp/tls/"*
for program in /bin/sh /bin/bash /bin/busybox; do
  if docker run --rm --entrypoint "$program" "$name-app" 2>/dev/null; then fail "there is a $program in the image"; fi
done

step "Start"
docker network create "$name" >/dev/null
docker volume create "$name-run" >/dev/null
docker volume create "$name-data" >/dev/null
docker run -d --name "$name-service" --network "$name" --network-alias service --read-only --cap-drop ALL \
  -e PORT=8443 -e TLS_CERT=/tls/cert.pem -e TLS_KEY=/tls/key.pem -v "$tmp/tls:/tls:ro" "$name-service" >/dev/null
# The fake Supervisor, and in the same place the settings the real one writes
docker run -d --name "$name-supervisor" --network "$name" -v "$name-run:/run/supervisor/api" -v "$name-data:/data" \
  -v "$tmp/bin/fakesupervisor:/fakesupervisor:ro" golang:1.26.12 sh -c '
    echo "{\"repair\": true, \"phone_home\": true, \"remote_access\": true}" >/data/options.json
    exec /fakesupervisor /run/supervisor/api/supervisor.sock "$(hostname -i):8123"' >/dev/null
for _ in $(seq 50); do
  if docker exec "$name-supervisor" test -S /run/supervisor/api/supervisor.sock; then break; fi
  sleep 0.2
done
fake() { docker exec "$name-supervisor" curl -fsS --unix-socket /run/supervisor/api/supervisor.sock "http://x/test/$1"; }
# A device with a problem calls every two minutes and not every ten
fake "set?what=tunnel&value=stopped"
docker run -d --name "$name-app" --network "$name" --network-alias app --read-only --cap-drop ALL \
  -e SUPERVISOR_SOCKET=/run/supervisor/api/supervisor.sock -e TZ=Europe/Brussels \
  -v "$name-run:/run/supervisor/api:ro" -v "$name-data:/data" \
  -v "$tmp/tls/cert.pem:/etc/ssl/certs/ca-certificates.crt:ro" "$name-app" >/dev/null
docker run -d --name "$name-operator" --network "$name" -e SSL_CERT_FILE=/tls/cert.pem \
  -v "$tmp/tls/cert.pem:/tls/cert.pem:ro" -v "$tmp/bin/lifeline:/usr/local/bin/lifeline:ro" \
  -v "$tmp/operator:/key.orig:ro" golang:1.26.12 sh -c 'install -m 600 /key.orig /key; exec sleep 900' >/dev/null
operator() { docker exec "$name-operator" "$@"; }

id="$(operator curl -fsS --retry 20 --retry-all-errors --retry-delay 1 http://app:8099/alive)"
echo "device $id"

step "The operator finds the device"
fingerprint="$(docker logs "$name-service" 2>&1 | grep -o 'SHA256:.*')"
operator lifeline setup https://service:8443 "$fingerprint" --key /key --agent none
for _ in $(seq 80); do
  if grep -q "$id" <<<"$(operator lifeline list 2>/dev/null)"; then break; fi
  sleep 1
done
operator lifeline list
operator lifeline add jan "$id"

step "Through the service, waits for the next call of the device"
operator lifeline run jan status | tee "$tmp/out"
grep -q "Core .*answers" "$tmp/out" || fail "status"
operator lifeline run jan diagnose >"$tmp/out"
grep -q "a line of /core/logs" "$tmp/out" || fail "diagnose"
if grep -q "s3cr3t" "$tmp/out"; then fail "diagnose shows the secret of the tunnel app"; fi

step "Through the tunnel"
operator lifeline run jan restart-tunnel --via app:8022
if operator ssh -F /root/.config/lifeline/ssh_config -o ProxyCommand=none -o HostName=app -o Port=8022 jan reboot; then
  fail "rebooted without --yes"
fi
operator sh -c 'printf "GET / HTTP/1.0\r\n\r\n" | ssh -F /root/.config/lifeline/ssh_config -o ProxyCommand=none -o HostName=app -o Port=8022 -W core:80 jan' | grep "this is Core"
fake calls | tee "$tmp/out"
grep -q "/addons/abc_newt/restart" "$tmp/out" || fail "the tunnel app was not started"

step "Small, and stops when asked"
docker stats --no-stream --format '{{.Name}} {{.MemUsage}}' "$name-app" "$name-service"
memory="$(docker stats --no-stream --format '{{.MemUsage}}' "$name-app" | sed 's/MiB.*//')"
[[ "${memory%.*}" -lt 30 ]] || fail "uses $memory MiB"
for container in app service; do
  SECONDS=0
  docker stop -t 10 "$name-$container" >/dev/null
  code="$(docker inspect -f '{{.State.ExitCode}}' "$name-$container")"
  [[ "$code" == 0 && $SECONDS -lt 5 ]] || fail "$container stopped after $SECONDS s with $code"
done
echo "All good"
