#!/bin/sh
# Prints the licenses of all code in our programs. They ask to come along with it.
set -eu
cd "$(dirname "$0")"
echo "== Go =="
cat "$(go env GOROOT)/LICENSE"
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Dir}}{{end}}{{end}}' ./cmd/... | sort -u | grep . |
  while read -r module folder; do
    printf '\n== %s ==\n' "$module"
    cat "$folder"/LICENSE*
  done
