# HiveAI Router

**The inference gateway of the Hive product line. Your models, your keys, your billing.**

HiveAI Router is a single, dependency-free Go binary that speaks the OpenAI wire format on the front and routes to any set of OpenAI-compatible providers on the back — with multi-account pools, round-robin rotation, tiered fallback on rate limits and outages, and a per-client-key usage ledger. It is the brain Hive (and any other OpenAI-compatible client) connects to.

```
            ┌──────────────────┐
 clients ──▶│  HiveAI Router  │──▶ provider A (accounts a1, a2, …)
 (Hive,     │  billing keys   │──▶ provider B … tiered fallback
 CLIs,      │  usage ledger   │──▶ provider C … round-robin
 anything   └──────────────────┘
 OpenAI-shaped)
```

## Why this router

| | |
|---|---|
| **One binary, zero dependencies** | The entire gateway is Go standard library + this repo. No supply chain, no runtime, nothing phones home. |
| **Never goes dark** | Tiered fallback: when an account rate-limits (429) or a provider dies, requests roll to the next account, then the next provider, inside the same request. A failing account cools down and self-heals. |
| **Billing built in** | Every completed request is metered by client key, model, provider and account — append-only JSONL you can read with `cat`, plus a `/v1/usage` summary endpoint for the operator. |
| **Client keys, not open relay** | Nothing upstream without a key. Per-key model allowlists, instant disable, masked keys in every ledger row. |
| **Byte-faithful proxying** | Request bodies pass through untouched; streamed responses are forwarded frame-for-frame — clients see exactly what the upstream sent. |

## Quick start

```bash
curl -fsSL https://releases.weir.social/hiveai-router/install.sh | bash
hiveai-router
```

Then configure `~/.hiveai/config.json` (see `config.example.json`):

```json
{
  "providers": {
    "nvidia": {
      "base_url": "https://integrate.api.nvidia.com/v1",
      "accounts": [{ "name": "main", "api_key": "nvapi-..." }],
      "models": ["z-ai/glm-5.3-flash"]
    },
    "backup": {
      "base_url": "http://10.0.0.4:8080/v1",
      "accounts": [{ "name": "vllm", "api_key": "local-token" }],
      "models": ["z-ai/glm-5.3-flash"]
    }
  },
  "routing": { "z-ai/glm-5.3-flash": ["nvidia", "backup"] },
  "keys": { "sk-hiveai-my-office": { "name": "Hive on this machine" } }
}
```

Use it exactly like any OpenAI endpoint:

```bash
curl http://127.0.0.1:20129/v1/chat/completions \
  -H "Authorization: Bearer sk-hiveai-my-office" \
  -H "Content-Type: application/json" \
  -d '{"model":"z-ai/glm-5.3-flash","messages":[{"role":"user","content":"hi"}],"stream":true}'
```

### Point Hive at it

In Hive: **Settings → Gateway profiles → Add** — base URL `http://127.0.0.1:20129/v1`, API key `sk-hiveai-my-office`. Every agent now runs through your router: your models, your fallback tiers, your metering. (Hive's gateway profiles were built for this — multiple router versions can run side by side, per-agent.)

## Concepts

| Concept | What it is |
|---|---|
| **Provider** | One OpenAI-compatible upstream: base URL + a pool of accounts + an optional model allowlist. An empty allowlist accepts any model name verbatim (wildcard). |
| **Account** | One credential for a provider. Requests rotate round-robin across healthy accounts; failing accounts cool down (default 30s). Keys may come from `api_key_file` instead of inline JSON. |
| **Routing chain** | `"routing": {"model": ["a", "b", "c"]}` — the tiered fallback order for that model. The chain is authoritative: when you write it, you own the order. Models without a chain resolve by provider allowlists. |
| **Client key** | The credential your customers/apps present. Optionally restricted to specific models; disable revokes instantly. |
| **Policy** | `max_retries` (default 4) bounds total attempts per request; `cooldown_seconds` (default 30) sets the self-heal window. |

### Endpoints

| Endpoint | Auth | What it does |
|---|---|---|
| `POST /v1/chat/completions` | client key | Chat completions, streamed or not, with live failover |
| `GET /v1/models` | client key | The router's aggregated catalog |
| `GET /v1/usage` | `HIVEAI_TOKEN` operator env | Billing rollups by key and model |
| `GET /healthz` | none | Liveness |

## Security

- **Loopback by default.** A non-loopback bind requires editing `server.bind` *and* setting `server.allow_remote: true` by hand.
- **Client keys never stored in logs**: the ledger masks to `••••` + last 4. Config is `0600` in a `0700` home; account keys may live in external files (`api_key_file`).
- **Failed-key rate limit**: 20 failures/minute process-wide locks the auth gate.
- **Operator usage data is separate**: `/v1/usage` requires the `HIVEAI_TOKEN` env secret — clients never see each other's spend.
- **No telemetry.** The binary makes exactly the connections you configure.

Full analysis in each package's doc comments; report findings to the Company's security contact before launch.

## Development

```bash
scripts/verify.sh            # vet + race tests + build + boot probe
go test -race ./...          # the suite
scripts/release.sh v0.1.0    # 6-platform artifacts + checksums
```

Zero third-party Go dependencies is a standing product rule.

## Roadmap

The v0.1 core is complete and verified (failover and the full Hive→Router→upstream chain are covered by tests and a live smoke). Next, in revenue order:

1. **Quota tracking** — per-account consumption windows and reset countdowns (informed by how mature gateways do it; original implementation).
2. **Admin dashboard** — keys, providers, health, and the ledger as an operator UI.
3. **Per-key pricing tables** — turn the token ledger into dollar billing per customer.
4. **OAuth account pools** — subscription-based upstreams as pool members.
5. **Token-saving transforms** — optional, opt-in, and before-format-translation.

## License

Proprietary — © 2026 Weir Social. All rights reserved. See [LICENSE](LICENSE) and [NOTICE](NOTICE). Routing and fallback concepts were informed by a survey of publicly documented gateways (including 9Router, MIT); no third-party code is included.
