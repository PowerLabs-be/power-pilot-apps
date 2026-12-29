#!/usr/bin/env bash
# Tests everything but the images.
set -euo pipefail
cd "$(dirname "$0")"
supervisor=2026.12.4

(
  cd src
  # The Go that the images are built with, also when this computer has another one
  GOTOOLCHAIN="go$(sed -n 's/^go //p' go.mod)"
  export GOTOOLCHAIN
  unformatted="$(gofmt -l .)"
  [[ -z "$unformatted" ]] || { echo "Run gofmt on: $unformatted" >&2; exit 1; }
  go vet ./...
  go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...
  go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...
  go test -race ./...
  for system in darwin linux windows; do
    GOOS=$system go build -o /dev/null ./cmd/lifeline
  done
)

arch="$(docker version --format '{{.Server.Arch}}')"
docker run --rm --network none -v "$PWD:/repo:ro" --entrypoint python3 \
  "ghcr.io/home-assistant/${arch/arm64/aarch64}-hassio-supervisor:$supervisor" /repo/tests/config.py /repo
