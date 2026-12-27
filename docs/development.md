# Development

You need Go 1.26, Node 22, and rustup to build the embedded Switchyard WASM guest.

```bash
make switchyard                             # SDK source and WASM guest
make test                                   # Go tests
make build                                  # UI + binary
YARDMASTER_DATA=./data YARDMASTER_ADMIN_PASSWORD=devpassword1 ./yardmaster
cd web && npm run dev                       # UI with live reload, proxied to :8080
```

Before committing, run `make check`: `go vet ./...`, `gofmt -l cmd internal`, `go test ./...` and
`npm run build` in `web/`, which must finish with no warnings. For UI changes, also run the app and
look at the page.

GitHub Actions runs the same checks on every pull request and on `main`
(`.github/workflows/ci.yml`), with the Go tests under the race detector (`go test -race ./...`). It
also builds the Docker image and runs `yardmaster selftest` against the embedded guest. The Go and
image jobs use the same resolved Switchyard SHA.

## Releasing

YardMaster versions follow Switchyard's: YardMaster `v0.5.0` is built on Switchyard `v0.5.0`.
The release branch `release/0.5` uses Switchyard Go bindings `v0.5.0` from the Go proxy. It
drops the local module replacement and verifies the published guest and license files.
Publishing a GitHub release runs
`.github/workflows/release.yml`, which builds the image for `linux/amd64` and `linux/arm64`, each
on its own native runner (no emulation), smoke-tests both, and pushes them to
`ghcr.io/bricke/yardmaster` as one multi-platform image tagged `0.5.0`, `0.5` and `latest` (a
pre-release such as `v0.6.0-rc.1` gets only its own tag). Running that workflow by hand from the
Actions tab, on any branch, builds and tests both platforms without pushing, and keeps each image
for a day as a download, to try on real hardware (`gh run download <run> -n image-linux-arm64`, then
`docker load < yardmaster-linux-arm64.tar.gz`).

The [architecture](architecture.md) covers the code layout and the reasoning behind it.
