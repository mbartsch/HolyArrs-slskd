# Repository guide

This repository contains the standalone HolyArrs music source and downloader
plugin for slskd. It uses Go 1.23 or newer and the standard library.

## Code and configuration

- `main.go` handles plugin configuration and dispatches HolyArrs hooks.
- `api.go` wraps the slskd HTTP API. `source.go` searches for albums and builds
  offers. `downloader.go` manages download batches and reports their status.
- `state.go` persists offers and download records across restarts. Preserve
  compatibility with existing state and keep enqueue retries idempotent.
- Keep settings in `holyarrs-plugin.json`, their handling in Go, and setup
  instructions in `README.md` consistent. Preserve the supported HolyArrs
  and slskd versions unless the change explicitly updates them.
- Treat the slskd batch destination as a relative path. The path HolyArrs uses
  for imports must resolve within its own filesystem. Preserve batch ownership
  checks before altering transfers.
- Keep credentials, personal information, and machine-specific details out
  of source, tests, documentation, and logs. Use synthetic values in fixtures.

## Verification

- Run `gofmt` on changed Go files, then run `go vet ./...` and
  `go test -race ./...`. HTTP test fixtures require loopback networking.
- Run `./build.sh` to verify packaging for Linux amd64, arm64, and armv7.
  The script writes binaries and generated manifests under the ignored
  `build/` directory.
- For version changes, edit the source `holyarrs-plugin.json`. The build script
  adds a short binary checksum to each generated manifest version.
