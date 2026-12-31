# codex-balancer

<img width="3268" height="1438" alt="CleanShot 2026-09-15 at 11 57 29@2x" src="https://github.com/user-attachments/assets/530effd5-a001-485b-bc92-23340aadfd37" />

_I wrote this README by hand, no LLM :)_

Balancing usage across several ChatGPT Codex accounts.

## Install

```sh
go install github.com/supabitapp/codex-balancer@latest
```

## Running the proxy

```
codex-balancer server           # serve the proxy with a TUI at
```

The server runs at http://127.0.0.1:8317

- `/v1/responses` — HTTP `POST` (SSE or JSON) and WebSocket `GET`
- `/codex/responses` and `/v1/codex/responses` — equivalent HTTP `POST` and WebSocket `GET` aliases for pi
- `/v1/alpha/search`, `/v1/images/generations` and `/v1/images/edits` — unary `POST` proxies for Codex's standalone web search and image tools, sent with a pool account's credentials
- `/v1/audio/transcriptions` — OpenAI-compatible dictation `POST` (`multipart/form-data` with `file` and optional `language`, returns `{"text": …}`), transcribed by ChatGPT with a pool account; see [ROUTING.md](ROUTING.md#dictation-transcription)
- `/v1/quota` — cached per-account usage for [Supaterm](#show-quotas-in-supaterm)
- `/dashboard` — HTML dashboard
- `/stats` — JSON stats of the server, including the dashboard's estimated monthly API-price value, formatted monthly input and output token totals, and each account's reset countdown and 24-hour traffic share
- `/accounts` — add an account. On a real server, send this to your friends so they join the pool without exposing credentials.

In the TUI, press `r` to cycle an account through normal, priority, and paused routing, or space to pause/resume. The admin page's routing selector offers the same modes.

## CLI

There is a CLI to manage the accounts

```sh
codex-balancer accounts add                 # sign in through a local browser
codex-balancer accounts list
codex-balancer accounts mode you@example.com priority
codex-balancer accounts mode you@example.com paused
codex-balancer accounts mode you@example.com normal
```

Paused accounts stay in the pool but receive no routed requests. Existing connections restart so clients can reconnect to another account. Choose normal or priority to resume routing; space in the TUI restores the previous preference when resuming. Pauses persist across server restarts.

Routing uses included quota first. When no eligible account with included quota is available, accounts whose weekly quota is exhausted can serve requests using a positive credit balance or unlimited credits. Paused accounts, accounts that need reauthentication, cooldowns, and spend/overage limits are respected. An upstream usage rejection disables that account's credit fallback until its next usage poll.

With usage polling enabled, the server automatically redeems banked quota resets five minutes before they expire. It makes at most one automatic attempt per account in five minutes, even when multiple credits expire together. You can still use a reset earlier from the admin dashboard. Paused accounts and accounts that need reauthentication are skipped.

Adding an account preserves its existing model training setting.
Self-serve Business Pro Lite
(`self_serve_business_prolite`) accounts route using their per-account quota.
Other Business and Enterprise workspaces are displayed but excluded from routing.

Use the CLI to manage client API keys:

```sh
codex-balancer keys add my-laptop
codex-balancer keys list
codex-balancer keys rm my-laptop
```

`keys list` includes the input, cached, output, and total tokens attributed to
each key.

State lives in `~/.codex-balancer/state.db`.

## Show quotas in Supaterm

1. Run `codex-balancer keys add supaterm` on the balancer, or use an existing client key. This key can also make proxy requests and spend quota.
2. In Supaterm, open **Settings → Providers → Usage providers → Add HTTP source**.
3. Set **Endpoint URL** to `http://127.0.0.1:8317/v1/quota` if the balancer runs on the Supaterm server. For a remote balancer, use a direct HTTPS URL reachable from that server. Supaterm does not follow redirects.
4. Paste the key alone into **Bearer token** and save. Supaterm sends `Authorization: Bearer <key>`. Running the balancer with `-no-auth` also disables authentication for this endpoint.

`GET /v1/quota` returns HTTP quota v1 JSON for every pool account, including paused accounts. Each account has a stable, opaque ID and a masked email label such as `a***x@***.com`. When labels match, the balancer appends the first six characters of the ID. Accounts without a usable email keep a short fingerprint label.

The endpoint only reads the cache. Normal usage polling and proxy traffic update it. Known zero usage is shown. Unknown windows and windows past their reset are omitted until a fresh reading arrives. Without a reset time, the last reading stays visible until replaced. Reported durations determine the window type. When missing, primary defaults to session (monthly for Free and Go), and secondary defaults to weekly. A reported individual credit percentage appears as a separate monthly limit.

## Point Codex at it

On each machine that runs Codex, export a key from the server before starting
Codex:

```sh
export CODEX_BALANCER_API_KEY="<server-key>"
```

add that to your `~/.zshrc` or whatever env loading mechanism or shell you use.

Merge these settings into `~/.codex/config.toml`, keeping existing table entries:

```toml
model_provider = "balancer"

[features]
standalone_web_search = true

[model_providers.balancer]
name = "OpenAI"
base_url = "http://127.0.0.1:8317/v1"
model_catalog_url = "http://127.0.0.1:8317/v1/models"
env_key = "CODEX_BALANCER_API_KEY"
requires_openai_auth = true
supports_websockets = true
supports_standalone_web_search = true
```

These keys are defined in [Codex 0.161.0's configuration schema](https://github.com/openai/codex/blob/rust-v0.161.0/codex-rs/core/config.schema.json).

## Point pi at it

```sh
export CODEX_BALANCER_API_KEY="<server-key>"
```

Merge this into `~/.pi/agent/models.json`, keeping any unrelated providers:

```json
{
  "providers": {
    "openai-codex": {
      "baseUrl": "http://127.0.0.1:8317/v1",
      "apiKey": "$CODEX_BALANCER_API_KEY"
    }
  }
}
```

## Deployment

Every push to `main` runs `scripts/verify` and then `scripts/deploy-cubicle`
from `.github/workflows/deploy.yml`. The deploy script builds a linux/amd64
binary, uploads it to the Cubicle Box through the Cubicle API, swaps it in, and
restarts `codex-balancer.service`. It keeps the previous binary and restores it
unless the new one serves `/stats` within two minutes. The workflow reads the
`CUBICLE_API_KEY` (write scope) and `CUBICLE_BOX` secrets from the `production`
environment. The same variables deploy a clean local checkout.

The systemd units in `deploy/` are installed by hand in `/etc/systemd/system`;
the deploy script does not update them, and it needs a binary already in
`/usr/local/bin`. The tunnel unit reads its token from
`/etc/codex-balancer/tunnel.token`.

## Observability

```sh
OTEL_EXPORTER_OTLP_ENDPOINT=http://127.0.0.1:4318 codex-balancer server -no-tui -json -otel
```

See [OBSERVABILITY.md](OBSERVABILITY.md) for trace configuration, privacy/buffering
limits, and how to check account-switch boundaries and actual cached-token usage.
Tracing is optional and does not change routing or retry behavior.

## Routing

Routing logic is in ROUTING.md.
