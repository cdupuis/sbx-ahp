#!/bin/sh
# Runs every check CI runs, in order, and stops at the first failure.
set -eu

cd "$(dirname "$0")/.."

echo "== gofmt"
unformatted=$(gofmt -l .)
if [ -n "$unformatted" ]; then
	echo "$unformatted"
	exit 1
fi

echo "== go vet"
go vet ./...

echo "== staticcheck"
go run honnef.co/go/tools/cmd/staticcheck@v0.8.2 ./...

echo "== govulncheck"
go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 ./...

echo "== go test"
go test -race -count=1 ./...
