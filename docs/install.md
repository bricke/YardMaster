# Installing and running YardMaster

YardMaster is a Go binary with the web UI and Switchyard WASM guest embedded.
Use the Docker image or [build the binary directly](#without-docker).

## Get the image

Each release is published as `ghcr.io/bricke/yardmaster` for `linux/amd64` and `linux/arm64`,
tagged with its version (`1.0.0`), its minor line (`1.0`) and `latest`; Docker picks the right one
for the host. A pre-release such as `1.0.0-beta.1` gets only its own tag. On amd64 it needs a CPU
with AVX2 (Intel Haswell, AMD Zen or newer), on arm64 a Neoverse N1 or newer (AWS Graviton 2,
Ampere Altra, NVIDIA Grace…), as Switchyard's own builds do.
Pin a version so an upgrade happens only when you choose it:

```bash
docker pull ghcr.io/bricke/yardmaster:1.0.0-beta.1
```

YardMaster 1.0 can't upgrade a 0.2 installation. To move from 0.2, remove the old container and its
data volume, then install 1.0 and set it up again.

On `main`, the image build compiles the Switchyard WASM guest from a resolved SHA.
Set `SHA` to reproduce a specific build.

```bash
make image            # tags yardmaster:latest and the YardMaster version
```

## Run it

Map the ports to the same numbers on the host, because YardMaster includes them in the addresses
it gives people.

```bash
docker run -d --name yardmaster --restart unless-stopped \
  -p 8080:8080 -p 8443:8443 \
  -v yardmaster-data:/data \
  -e YARDMASTER_SECRET_KEY="$(openssl rand -base64 32)" \
  ghcr.io/bricke/yardmaster:1.0.0-beta.1
docker logs yardmaster        # shows a one-time setup code
```

With an image you built, use `yardmaster` as the image name.

Store the `YARDMASTER_SECRET_KEY` value somewhere safe. It encrypts the provider keys you enter;
if you lose it, they can't be read back. A random key like the one above is best. A passphrase
also works: YardMaster stretches it with Argon2id, which makes guessing slow, but a short or
common one is still weak.

## Without Docker

Install Go 1.26, Node 22, and rustup. Run `make switchyard` to build the guest
and `make build` to build the binary. Use a writable data directory, which defaults to `/data`.

```bash
YARDMASTER_DATA=/var/lib/yardmaster \
YARDMASTER_SECRET_KEY="…" \
./yardmaster
```

To keep it running, use your service manager (systemd, for example) and set the environment
variables there. Applying a deployment swaps the routers in memory.

## First sign-in

1. Open `http://<host>:8080` and enter the setup code from the container log.
2. Choose the admin password.
3. Follow **Setup** to add providers, models and routes. The [user guide](guide.md) walks through
   each step.

To skip the setup code, set `YARDMASTER_ADMIN_PASSWORD` on the first start.

If you forget the admin password, run:

```bash
docker exec -it yardmaster yardmaster reset-password
```

## HTTPS

In **Settings**, give YardMaster the DNS name people use to reach it (or set
`YARDMASTER_PUBLIC_HOST`). YardMaster then creates its own certificate authority and serves HTTPS
on port 8443. The **Connect an agent** page links to the CA certificate so people can download it
and have their tools trust it.

To use your own certificate instead, put `custom.crt` and `custom.key` in `/data/tls/`.

## Behind another proxy

Set `YARDMASTER_AUTH=proxy` when a portal in front of YardMaster handles sign-in and TLS. The
`YARDMASTER_PROXY_*` variables tell YardMaster which headers and addresses to trust. See
[Identity and authentication](architecture.md#identity-and-authentication) and [Configuration](architecture.md#process-and-storage) in
the architecture.

If the proxy reaches YardMaster under a different name than the one in the browser (for example
`yardmaster:8080` on the Docker network while people open `https://ai.example.com`), it must send
the browser's host in `X-Forwarded-Host`, and `X-Forwarded-Proto: https` when it serves HTTPS.
Otherwise every change made in the UI is refused with "it didn't come from this site", and
**Connect an agent** shows the internal address instead of the one your coworkers use. Caddy and
Traefik send both by default; with nginx, add `proxy_set_header X-Forwarded-Host $http_host;`
(`$http_host` keeps the port, which the check needs) and
`proxy_set_header X-Forwarded-Proto $scheme;`. The audit log records the client's address from
the last value of `X-Forwarded-For`, the one your proxy appends (with nginx,
`proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;`). YardMaster believes these headers only from the trusted proxy: a request carrying
the shared secret, or one from an address in `YARDMASTER_PROXY_ADDRESSES`.

## Configuration

| Variable | Default | Purpose |
|---|---|---|
| `YARDMASTER_ADMIN_PASSWORD` | | Creates the admin with this password instead of asking for the setup code |
| `YARDMASTER_SECRET_KEY` | | Encrypts provider keys at rest (recommended) |
| `YARDMASTER_PUBLIC_HOST` | | The DNS name for HTTPS, instead of setting it in the UI |
| `YARDMASTER_TLS` | `auto` | Set `off` to serve plain HTTP only |
| `YARDMASTER_SHUTDOWN_TIMEOUT` | `30s` | How long in-flight requests get to finish during process shutdown |
| `YARDMASTER_USAGE_RETENTION_DAYS` | `90` | How long per-request usage rows are kept; monthly totals are kept |
| `YARDMASTER_AUDIT_RETENTION_DAYS` | `365` | How long the audit log is kept |
| `YARDMASTER_AUTH` | `builtin` | Set `proxy` to run behind another proxy that signs people in |
| Provider keys, e.g. `OPENROUTER_API_KEY` | | Used as is, and shown read-only in the UI |

The rest, including the ports and the proxy settings, are read in
[`internal/settings/settings.go`](../internal/settings/settings.go).

## Backups

Everything YardMaster keeps is in `/data`: the database, the provider keys, the applied deployment
and its history, and the certificates. Back up that volume. If you set `YARDMASTER_SECRET_KEY`,
store it separately. `/data` never contains prompts or responses.
