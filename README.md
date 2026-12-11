![YardMaster: a self-hosted LLM gateway for your team](docs/images/social-preview.png)

[![CI](https://github.com/bricke/YardMaster/actions/workflows/ci.yml/badge.svg)](https://github.com/bricke/YardMaster/actions/workflows/ci.yml)
[![License: AGPL-3.0](https://img.shields.io/badge/license-AGPL--3.0-blue)](LICENSE)
[![Go 1.26](https://img.shields.io/badge/go-1.26-00ADD8?logo=go&logoColor=white)](go.mod)
[![Svelte 5](https://img.shields.io/badge/svelte-5-FF3E00?logo=svelte&logoColor=white)](web/package.json)
[![Docker image](https://img.shields.io/badge/docker-ghcr.io-2496ED?logo=docker&logoColor=white)](https://github.com/bricke/YardMaster/pkgs/container/yardmaster)

YardMaster is a self-hosted gateway. It authenticates callers, uses the embedded
Switchyard SDK to select a model, and sends the request directly to the provider.
The SDK translates between OpenAI and Anthropic formats.

```
Tools    -- API token --> YardMaster /v1 -- provider HTTP --> model providers
Browsers -- session ----> YardMaster UI and admin API
```

Prompts and responses pass through but are never stored. YardMaster keeps only metadata: who sent
a request, the route and model, how many tokens, how long it took, and whether it worked.

![Dashboard](docs/images/dashboard.png)

## Set up routing

A wizard takes you through providers, models and routes. A route can send easy requests to a cheap
model and hard ones to a strong model, with a judge model deciding. YardMaster checks the config
with the embedded Switchyard SDK and shows what changed. An apply publishes a new deployment.
Requests in flight finish on the deployment they started with.

![Routes in the setup wizard](docs/images/setup-routes.png)

Every routing strategy is explained in the app, including how to choose a judge.

![Strategy help](docs/images/strategy-help.png)

## One gateway for everyone

The admin adds people. Each person creates their own tokens and follows a setup guide for their
tool. Any OpenAI- or Anthropic-compatible tool works unchanged. Nobody sees the provider keys, and
deactivating one person cuts off only their access.

![Connect an agent](docs/images/connect-agent.png)

## See who uses what

Usage by person, token, route, model and tier. You can see how much traffic the router kept off
the expensive models, what the judge itself cost and, once you enter your prices, estimated costs.
People see only their own usage; the admin sees everyone's.

![Usage](docs/images/usage.png)

## Also included

- Reasoning controls per model, in the format each provider accepts, and a timeout per provider.
- HTTPS with YardMaster's own certificate authority, or your own certificate.
- An audit log of every change.
- A trusted-proxy mode, for running behind another proxy that handles sign-in and TLS.

## Quick start

```bash
docker run -d --name yardmaster --restart unless-stopped \
  -p 8080:8080 -p 8443:8443 -v yardmaster-data:/data \
  -e YARDMASTER_SECRET_KEY="$(openssl rand -base64 32)" \
  ghcr.io/bricke/yardmaster
docker logs yardmaster        # shows a one-time setup code
```

Then open `http://<host>:8080`. Keep the secret key safe: it encrypts your provider keys, and
without it they can't be read back. [install.md](docs/install.md) has the full steps, how to build
the image yourself, and how to run YardMaster without Docker.

## Documentation

- [Installing and running](docs/install.md): the image or a standalone build, first sign-in, HTTPS,
  running behind another proxy, configuration and backups.
- [User guide](docs/guide.md): every screen, for the admin and for users.
- [Tested with](docs/tested.md): the providers and models tried so far, and what we learned.
- [Development](docs/development.md): building, running locally and the checks to run before
  committing.
- [Architecture](docs/architecture.md): components, request paths, data on disk and the code
  layout.
- [Security](SECURITY.md): how to report a vulnerability, and what's in scope.
- [Contributing](CONTRIBUTING.md): issues and suggestions are welcome; pull requests aren't
  accepted yet.

## Design principles

- **Upstream stays untouched.** YardMaster embeds the public Switchyard Go SDK and its WASM guest.
- **Honest numbers.** Unknown values show as unknown, never as zero. Costs are estimates and are
  labeled as such.
- **Secrets stay secret.** Keys, tokens and passwords are never shown, returned or logged.
- **Maintainable by people.** Go and Svelte with few dependencies, plain code, and one obvious
  place for each concern.

## License

YardMaster is licensed under the [GNU Affero General Public License v3.0](LICENSE). For other
licensing terms, contact the author.

The Docker image also contains Switchyard, which is licensed under Apache-2.0; its `LICENSE` and
`NOTICE` files are in `/usr/share/doc/switchyard/` in the image.
