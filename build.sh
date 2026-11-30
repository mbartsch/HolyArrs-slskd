#!/bin/sh
# Builds build/<arch>/{plugin,holyarrs-plugin.json}; the manifest version carries the binary's short sha (0.1.1-1a2b3c4d).
set -eu
cd "$(dirname "$0")"
go vet ./...
go test -race ./...
for t in amd64:amd64: arm64:arm64: armv7:arm:7; do
	dir=${t%%:*} rest=${t#*:}
	arch=${rest%%:*} arm=${rest#*:}
	CGO_ENABLED=0 GOOS=linux GOARCH=$arch GOARM=$arm go build -trimpath -mod=readonly -o "build/$dir/plugin" .
	sha=$(sha256sum "build/$dir/plugin" | cut -c1-8)
	sed -E "s/(\"version\": \"[0-9]+\.[0-9]+\.[0-9]+)[^\"]*\"/\1-$sha\"/" holyarrs-plugin.json >"build/$dir/holyarrs-plugin.json"
	grep -q "\"version\": \"[0-9.]*-$sha\"" "build/$dir/holyarrs-plugin.json"
	echo "$dir: $(grep -o '"version": "[^"]*"' "build/$dir/holyarrs-plugin.json")"
done
