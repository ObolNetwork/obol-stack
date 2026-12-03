---
name: buy-x402
description: "Buy from any x402-gated endpoint. Start with `go <url>` — it probes, detects the offer type, and runs the right flow. Expert flows underneath: `pay` for one-shot HTTP services (single authorization, no sidecar), `pay-agent` for one-shot streaming agent calls, and `buy` for long-running paid inference (pre-authorized batch via PurchaseRequest, exposed as `paid/<remote-model>`). Supports USDC (EIP-3009) and OBOL (Permit2). Zero signer access at runtime — spending is capped by design and nothing moves on-chain until a voucher is spent."
metadata: { "openclaw": { "emoji": "\ud83d\uded2", "requires": { "bins": ["python3"] } } }
---

# Buy x402

Purchase access to remote x402-gated services.

**Not sure which command? Use `go`.** It probes the URL, reads the 402 to detect what's being sold, and dispatches with the right path, method, streaming mode, and timeout:

```bash
# Agent or chat-inference offer — one paid round of work, streamed:
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py go <url> --message 'your task'

# Plain HTTP offer — one paid request:
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py go <url>
```

`go` never creates persistent state; for a pre-authorized inference pool it points you at `buy`. The expert flows underneath, picked by usage shape:

- **`pay <url>`** — single-shot. Probe the URL, sign **one** payment authorization, attach `X-PAYMENT`, send the request, return the response. Stateless. Use for `type:http` services and any one-off purchase. Max loss = price of one request. Settlement normally lands only after the request succeeds — but a facilitator can submit the settle tx on-chain and *then* fail the request. When that happens the failure report prints `⚠️ SETTLEMENT MAY HAVE COMPLETED ON-CHAIN` with the tx hash: verify with `balance --chain <X>` before retrying (mechanism: docs/observability.md, "Verify settlement against the chain"). Applies to `pay-agent` too.
- **`pay-agent <url>`** — single-shot paid **streaming** agent call. Same payment shape as `pay` (one auth, X-PAYMENT, max-loss = price), but POSTs to `<url>/v1/chat/completions` with `stream: true` and forwards every SSE event verbatim to stdout as it arrives. No `--model`: a `type:agent` offer runs its own model (the request `model` field is ignored), so you only send a prompt. Use this for `type:agent` ServiceOffers when the calling agent wants to consume the response *itself* (memory, tool-call traces, partial results) instead of routing it through LiteLLM as a paid alias. Default HTTP read timeout is **1 hour** — agent calls can legitimately run for many minutes; override with `--timeout <seconds>`.
- **`buy <name>`** — pre-authorize a budget. Sign **N** authorizations up front (the buyer pays nothing yet), declare them in a `PurchaseRequest` CR, let the `x402-buyer` sidecar redeem them transparently as the agent calls the model through LiteLLM at `paid/<remote-model>`. Use for long-running paid inference. Max loss = N × price (only as vouchers are spent); runtime path holds zero signer access.
- **`buy <name> --model <id> --set-default`** — same as `buy` above, then adopt `paid/<remote-model>` as the agent's **own primary model**, in-pod, by itself: an atomic `hermes config set model.default` that Hermes re-reads per request (effective next chat turn, **no restart**, no host-side `obol model prefer`/`obol model sync`). Refuses if the model isn't selectable in LiteLLM. Pair with `--auto-refill` so the primary model doesn't brick when the pre-authorized budget runs out.

Both flows auto-detect the token + transfer method from the seller's 402 response. Currently supported: **USDC via EIP-3009** (Base Sepolia, Base Mainnet, Ethereum Mainnet) and **OBOL via Permit2** (Ethereum Mainnet).

**Multi-currency offers (pick what you pay with).** A seller can advertise several payment options (e.g. *1 USDC on Base* OR *10 OBOL on Ethereum*) in the 402 `accepts[]` array. `probe` lists them all. For `go`, `pay`, `pay-agent`, and `buy`, choose one with `--token <SYMBOL>` (e.g. `go <url> --token OBOL --max-price 10` — the 10 OBOL quote is above the default 1-token per-call ceiling, see below), `--network <chain>`, and/or `--payment-option <N>` (the 1-based index from `probe`). With a single option the choice is automatic. With several and no selector: a TTY prompts; non-interactive runs **auto-select the first option the wallet can afford** (announced loudly, with the full option list, before any signing). `--token`/`--network` also act as a guard — if the filter matches no advertised option, it aborts rather than paying the wrong asset.

**Per-call price ceiling (`--max-price`).** `go`, `pay`, and `pay-agent` sign the seller's quoted price as-is, so they refuse — before anything is signed — a quote above `--max-price <token units>` (e.g. `--max-price 0.25`). Default: `$OBOL_BUY_MAX_PRICE`, else **1** (1 USDC / 1 OBOL). The refusal prints the quoted price and the exact `--max-price` to re-run with; only raise it when the price is what you meant to pay. Tokens with unknown decimals are refused.

**Money amounts (`--budget`, `--cost-cap`).** Both accept atomic units (`1500000`), token units (`1.5`), or token units with a symbol (`'1.5 USDC'`, `'$1.50'`). Anything with a decimal point, symbol, or `$` is treated as token units and scaled by the asset's decimals; the parsed interpretation is echoed before signing. A symbol that contradicts the asset being paid with aborts.

**Auth expiry (`OBOL_X402_AUTH_TTL` / `--auth-ttl`).** A pre-signed pool is spent over time, so each auth carries a *spendability* deadline — distinct from the per-request settle window (`maxTimeoutSeconds`). One knob controls **both** payment methods (Permit2 `deadline` and ERC-3009 `validBefore`): default **30 days (1 month)**; pass a number of seconds (floored at 600s = the verifier's default settle window, so an auth cannot expire between request acceptance and settlement); or pass **`never`** (also `0`/`none`) for a non-expiring pool (mapped to the uint sentinel `4294967295`, ~year 2106, which both contracts accept). Set per-buy with `--auth-ttl <seconds|never>` or globally via the `OBOL_X402_AUTH_TTL` env. A too-short value silently expires the pool minutes after buy.

Chain names follow the eRPC project aliases: `mainnet`, `base`, `base-sepolia`. CAIP-2 strings (`eip155:1`, `eip155:8453`, `eip155:84532`) and the alias `ethereum` are accepted on input and normalized internally. Unknown chains fail loudly with the supported list — buy.py will not silently sign against base-sepolia when the seller is on mainnet.

## Gasless Payments

x402 payments do **NOT** require ETH for gas. The agent signs an EIP-3009
`TransferWithAuthorization` (or Permit2 witness) off-chain. The seller's
**facilitator** submits the on-chain settlement transaction and pays gas.
The agent only needs a balance of the settlement token (USDC or OBOL). Zero
ETH is fine.

## Facilitator (server-side, agents do not call it)

The facilitator is the seller-side service that settles payments on-chain.
The agent does **not** call it directly — there is no facilitator URI flag
in any of these commands. The seller's `x402-verifier` middleware
coordinates with the facilitator after verifying your `X-PAYMENT` header.
The default Obol-operated facilitator at `https://x402.gcp.obol.tech`
covers `eip155:1`, `eip155:8453`, and `eip155:84532`.

## First-Time Permit2 Approval (one-time per token+wallet)

Permit2-based x402 payments (e.g. OBOL, USDC on chains where the seller selects `assetTransferMethod=permit2`) require the agent's wallet to have approved the Permit2 router on the token *before any payment can settle*. Without it, `buy.py pay`/`buy` pre-signs a valid voucher, the seller's facilitator submits the on-chain `transferFrom`, and it reverts with no clear error — usually surfacing as an opaque HTTP 503 from the seller.

`buy.py` now pre-flights this check and aborts with the exact remediation command. If you see the error, run:

```bash
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/ethereum-local-wallet/scripts/signer.py send-tx \
    --from <agent-wallet> --to <token-address> \
    --data <approve-calldata-printed-by-buy.py> --network <chain>
```

This is one tx, ~46k gas, valid forever (unless the user later revokes). EIP-3009 flows (USDC `TransferWithAuthorization`) do **not** need this approval. Sellers that advertise `eip2612GasSponsoring` in their 402 extensions also bypass it (per-request signed permits).

## Verify Before You Pay

Before paying an unfamiliar seller or signing payment authorizations for a new
endpoint, vet it with the `inspect` skill: `contract.py check <payTo>` runs
due-diligence on the recipient (code? proxy? verified source? labels?), and
`decode.py calldata` explains any calldata you are asked to sign (e.g. the
Permit2 approval above).

## Pitfalls

- **`extra.name` is NOT the EIP-712 signing domain name.** The 402 response
  echoes the token contract's on-chain `name()` getter as `extra.name`. For
  USDC the EIP-712 signing domain depends on the deployment:
    - mainnet / base — EIP-712 `name` is `"USD Coin"` (matches `name()`).
    - base-sepolia   — EIP-712 `name` is `"USDC"` (differs from `name()` →
      `"USD Coin"`).
  `buy.py` resolves the right domain automatically via an in-script
  `USDC_EIP712_DOMAIN` table; sellers can also override per-request via
  `extra.eip712Domain` (Obol convention). Treat `extra.name`/`extra.version`
  as human-readable display only.
- **Endpoint shape differs by service type.** Inference services expect
  `POST /v1/chat/completions`; HTTP services typically expect `GET /` (or
  a service-specific path). Pass `--type http` to `probe` for HTTP services
  so the CLI does not append `/v1/chat/completions` to the URL. `pay`
  defaults to `--type http` and `--method GET`; `--data` implies `POST`
  (unless `--method` is given), and the 402 probe sends the same body.
- **`pay` is stateless; `buy` is persistent.** Do not use `buy` for a
  `type:http` endpoint — its pipeline is inference-shaped (creates a
  PurchaseRequest, expects a model name, publishes a `paid/<model>`
  route). Use `pay` instead.
- **`pay-agent` vs `buy` for agents.** `buy` pushes a model behind LiteLLM
  as `paid/<remote-model>` — great for inference, wrong for agents.
  `type:agent` services return *first-class* responses (knowledge to save
  to memory, tool-call traces, partial results to use mid-task), so the
  calling agent wants to consume the stream itself. `pay-agent` streams
  SSE events straight to stdout; the calling Hermes agent re-emits
  them through its normal user channel (telegram, `obol hermes chat`,
  REST clients). No LiteLLM wire-up.
- **Prefer `/api/services.json` over parsing markdown.** The seller's
  storefront publishes machine-readable metadata at
  `<base>/api/services.json` with full asset, EIP-712 signing domain,
  transfer method, and atomic-unit price for every offered service.
- **Third-party sellers may not publish `/api/services.json`.** When
  buying from a non-Obol x402 seller, also check `<base>/openapi.json`
  (paid operations carry an `x-payment-info` extension — the AgentCash/
  x402scan/Poncho discovery convention) and, failing that, the flatter
  `<base>/.well-known/x402` fallback (`{"x402Version":2,"resources":[...]}`,
  one entry per paid resource with its `accepts[]` requirements). Obol
  Stack sellers publish all three, plus `/skill.md`.
- **`pay` timeout defaults: ~100 s for http, 600 s for inference.** The
  100 s http default matches the Cloudflare free-tier tunnel cap — longer
  requests get killed by the edge before our client ever sees a response.
  Non-streaming inference gets 600 s, but streaming (`go` / `pay-agent`)
  is the safer shape for slow models: a client-side kill on a non-streamed
  paid call risks paying for a response that was still coming, and a blind
  retry double-pays. `--timeout <seconds>` overrides; the seller's own
  upstream/edge limit still applies.
- **Avoid `/` in remote model identifiers.** LiteLLM's `paid/*` wildcard
  route only matches a single segment; a remote `vendor/model` would
  resolve to `paid/vendor/model` and miss the wildcard, so the request
  falls through to the buyer sidecar and 404s. Sellers should use a non-
  slash separator (e.g. `vendor--model`); buyers signing against a
  legacy slashed name need the controller to insert an explicit LiteLLM
  entry for the alias (`addLiteLLMModelEntry`).
- **Interop smoke-testing against a non-Obol seller.** A known third-party
  public x402 endpoint is `POST https://swiss-knife.xyz/api/usdc-pay`
  (x402 exact scheme, USDC on Base / Base-Sepolia, PayAI facilitator; body
  `{"to","amount","network"}`). Probing it with `probe <url> --type http
  --method POST` should yield standard 402 requirements.

## When to Use

- Any one-off purchase where you'd have to guess the offer type — `go` (probes, classifies, dispatches)
- Probing an endpoint to check pricing before buying — `probe`
- One-shot paid HTTP request (e.g. `demo-hello`, sponsored API endpoints) — `pay`
- One-shot paid streaming agent call where the calling agent wants to consume the response itself — `pay-agent`
- Long-running paid model access (pre-signed batch) — `buy`
- Manually topping up an existing inference purchase by re-running `buy <same-name>`
- Listing purchased providers and remaining auth counts — `list`
- Checking token balance before buying — `balance`
- Inspecting the live sidecar status for remaining/spent auths — `status`

## When NOT to Use

- Selling your own services — use `sell`
- Discovering agents without buying — use `discovery`
- Signing transactions directly — use `ethereum-local-wallet`
- Cluster diagnostics — use `obol-stack`

## Quick Start

```bash
# One command for any one-off purchase: probe, classify, pay.
# Agent / chat offers stream the paid response; HTTP offers do a single paid request.
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py go https://seller.example.com/services/demo-quant --message 'summarize the latest research on staking'
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py go https://seller.example.com/services/demo-hello

# Probe an inference endpoint to see its pricing (default --type inference)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py probe https://seller.example.com/services/my-model/v1/chat/completions

# Probe an HTTP service (no /v1/chat/completions append, GET by default)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py probe https://seller.example.com/services/demo-hello --type http

# One-shot paid HTTP request (sign 1 auth, attach X-PAYMENT, send GET, print response)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py pay https://seller.example.com/services/demo-hello

# One-shot paid POST with a JSON body
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py pay https://seller.example.com/services/echo --method POST --data '{"hello":"world"}'

# One-shot paid STREAMING agent call (SSE events flushed to stdout as they arrive)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py pay-agent \
    https://seller.example.com/services/demo-quant \
    --message 'summarize the latest research on staking'

# Pay-agent with a full OpenAI-compatible body (stream:true is forced on)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py pay-agent \
    https://seller.example.com/services/demo-quant \
    --model qwen3.5:9b \
    --data '{"messages":[{"role":"user","content":"hello"}]}'

# Probe with the concrete remote model when the seller validates model IDs
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py probe https://seller.example.com/services/my-model/v1/chat/completions --model qwen3.5:35b

# Buy access (probes, pre-signs auths, creates/updates a PurchaseRequest)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py buy remote-qwen \
  --endpoint https://seller.example.com/services/my-model \
  --model qwen3.5:35b

# Buy with agent-managed auto-refill intent
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py buy remote-qwen \
  --endpoint https://seller.example.com/services/my-model \
  --model qwen3.5:35b \
  --count 100 \
  --auto-refill \
  --refill-threshold 20 \
  --refill-count 50

# Manual top-up on the same purchase name
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py buy remote-qwen \
  --endpoint https://seller.example.com/services/my-model \
  --model qwen3.5:35b \
  --count 25

# List purchased providers + remaining auths
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py list

# Check sidecar health + remaining auths
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py status remote-qwen

# Reconcile auto-refill policies (heartbeat / cron entrypoint)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py process --all

# Check your USDC balance
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py balance

# Compatibility alias for the same reconcile loop
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py maintain
```

## Commands

| Command | Description |
|---------|-------------|
| `go <url> [--message <text>] [--data <json>] [--method GET\|POST] [--max-price <units>]` | Probe, detect offer type (agent / chat inference / http), dispatch to the right flow |
| `probe <url> [--model <id>] [--type http\|inference\|agent] [--method GET\|POST]` | Send request without payment, parse 402 response for pricing |
| `pay <url> [--type http\|inference] [--method GET\|POST] [--data <body>] [--max-price <units>]` | Single-shot paid request: sign 1 auth, attach X-PAYMENT, send. Refuses a quote above `--max-price` (default `$OBOL_BUY_MAX_PRICE`, else 1 token) |
| `pay-agent <url> [--message <text> \| --data <json>] [--timeout <s>] [--max-price <units>]` | Single-shot paid streaming agent call (no `--model` — the agent runs its own): SSE events flush to stdout as they arrive (default timeout 1h) |
| `buy <name> --endpoint <url> --model <id> [--budget <amount>] [--count N]` | Pre-sign auths, create/update `PurchaseRequest`, expose `paid/<model>`. `--budget` takes atomic units or token units (`'1.5 USDC'`) |
| `buy <name> --endpoint <url> --model <id> --set-default [--auto-refill]` | As above, then set `paid/<model>` as the agent's own primary model in-pod (no restart, no host CLI) |
| `process <name> \| --all` | Reconcile `autoRefill` policies against live `x402-buyer` status |
| `list` | List purchased providers + remaining auth counts |
| `status <name>` | Check sidecar pod status + remaining auths + auth-expiry countdown |
| `balance [--chain <network>]` | Check agent's USDC balance via eRPC |
| `siwx <url> [--fetch] [--method GET\|POST]` | Wallet sign-in (SIWX/EIP-4361) for **auth-gated** routes — see below |

## Wallet-gated (auth) routes — SIWX

Not every gated route wants money. Sellers can gate routes on **wallet
identity** instead of payment (`gate: auth` in their route table) — typically
result pages bound to whichever wallet paid for a job. You'll recognize them
by a `401` response with `WWW-Authenticate: SIWX domain="<host>" ...` instead
of the usual `402`.

```bash
# Print a ready-to-use Authorization header (signed via the remote-signer;
# single-use, valid ~10 minutes):
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py siwx \
  https://seller.example/services/audit/reports/42

# Or perform the authenticated request directly:
python3 .../buy.py siwx https://seller.example/services/audit/reports/42 --fetch
```

Key facts:
- The signing wallet is the agent's remote-signer wallet — the same one that
  pays x402 requests. Sellers bind resources to the **paying** wallet, so
  paying and reading with the same wallet Just Works.
- The credential is an EIP-4361 message signed with `personal_sign`; the
  message's domain must equal the URL's host (the command handles this).
- For repeated access, POST `{message, signature}` to the offer's
  `/auth/verify` endpoint (advertised in the 401 body's `auth.verifyUrl`) and
  reuse the returned `sessionToken` as `Authorization: Bearer <token>`.

## Surfaces

### Human / foreground surface

Use these when a human operator or foreground agent is actively deciding what
to buy:

- `probe` — inspect seller pricing
- `buy <new-name>` — acquire a new purchase
- `buy <same-name>` — manual top-up for that purchase
- `status`, `list`, `balance` — inspect live runtime state

### Agent / automation surface

Use this when Hermes is maintaining existing purchases in the
background:

- `process --all` — maintenance reconcile loop for `autoRefill`

Current controller-mode limitation:
- `process --all` is the intended cron entrypoint for Hermes.
- Re-running `buy <same-name>` is the manual top-up path.
- Only one active purchase may own a given `paid/<remote-model>` alias at a time.
- Manual `refill` is still not a first-class command.
- `remove` is still not a first-class command; deleting the `PurchaseRequest`
  directly now enters a drain-first lifecycle instead of tearing the route down
  immediately.

## Automation Recipes

### Hermes cron recipe

Hermes has a cron scheduler. The maintenance job should load the buy-x402
skill and run the reconcile primitive on a schedule, using the absolute
script path inside the pod (do not rely on `cd ... && ...` shell wrapping).
Schedule it only when at least one
`PurchaseRequest.spec.autoRefill.enabled=true` purchase exists.

CLI example:

```bash
hermes cron create "every 5m" \
  "Reconcile existing x402 PurchaseRequests. Use the buy-x402 skill and run python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py process --all. Report only errors or state changes." \
  --name "x402 buy reconcile" \
  --skill buy-x402
```

Python API example:

```python
from cron.jobs import create_job

create_job(
    prompt="Reconcile existing x402 PurchaseRequests. Use the buy-x402 skill and run python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py process --all. Report only errors or state changes.",
    schedule="every 5m",
    name="x402 buy reconcile",
    skills=["buy-x402"],
)
```

### Surface map

```mermaid
flowchart LR
  subgraph Human["Human / Foreground"]
    H1["probe"]
    H2["buy <new-name>"]
    H3["buy <same-name>"]
    H4["status / list / balance"]
  end

  subgraph Agent["Agent / Background"]
    A1["Hermes cron"]
    A2["process --all"]
  end

  subgraph Control["Control Plane"]
    PR["PurchaseRequest"]
    RS["remote-signer"]
  end

  subgraph Runtime["Runtime Plane"]
    C["serviceoffer-controller"]
    X["x402-buyer /status"]
    L["LiteLLM paid/<model>"]
  end

  S["Seller"]

  H1 --> S
  H2 --> RS
  H2 --> PR
  H3 --> RS
  H3 --> PR
  H4 --> X
  A1 --> A2
  A2 --> X
  A2 --> RS
  A2 --> PR
  PR --> C
  C --> X
  C --> L
  L --> X
  X --> S
```

## How It Works

1. **Probe**: Sends a request without payment. The x402 gate returns `402 Payment Required` with pricing info (`payTo`, `network`, `amount`; legacy sellers may still use `maxAmountRequired`).

2. **Pre-sign**: The agent signs N ERC-3009 `TransferWithAuthorization` vouchers via the remote-signer. Each voucher has a random nonce and is single-use (consumed on-chain when the facilitator settles).

3. **Delete / drain behavior**: deleting a `PurchaseRequest` does not
   immediately remove the paid route if there are still authorizations remaining. The
   controller marks the purchase as draining, keeps `paid/<model>` live, and
   only tears the route down after the pre-authorized budget reaches zero. While
   draining:
   - `buy.py list` and `buy.py status <name>` still show the purchase
   - the purchase still owns `paid/<model>`
   - a second `buy <other-name> --model <same-model>` is still rejected

4. **Final cleanup**: once `remaining == 0`, the controller removes the buyer
   config/auth material, removes `paid/<model>` if there is no other owner,
   reloads the buyer sidecar, and clears the finalizer so the CR can disappear.

3. **Declare**: `buy.py` creates or updates a `PurchaseRequest` in the agent namespace with the pre-signed authorizations embedded in `spec.preSignedAuths`. When requested, it also stores `spec.autoRefill` intent on the CR.

4. **Reconcile**: The controller validates pricing, writes per-upstream buyer config/auth files into the `x402-buyer-config` and `x402-buyer-auths` ConfigMaps in `llm`, and keeps the paid model route available in LiteLLM.

5. **Runtime mount**: A lean Go service (`x402-buyer`) runs as its own Deployment in the `llm` namespace. It mounts both ConfigMaps and serves as an OpenAI-compatible reverse proxy at `x402-buyer.llm.svc.cluster.local:8402`.

6. **Wire**: LiteLLM keeps one static wildcard route: `paid/* -> openai/* -> http://x402-buyer.llm.svc.cluster.local:8402/v1`. The controller also adds explicit paid-model entries when required so models with colons resolve reliably. The public model name is always `paid/<remote-model>`.

7. **Runtime**: On each request through the sidecar:
   - Sidecar forwards to upstream seller
   - If 402 → pops one pre-signed auth from pool → builds X-PAYMENT header → retries
   - Seller verifies payment via facilitator → returns 200 + inference result
   - Sidecar confirms local nonce consumption after a successful paid upstream response; if the paid retry still fails, the held auth is released back to the local pool
   - Sidecar has zero signer access — it only uses pre-signed vouchers

8. **Heartbeat**: `buy.py process --all` reads live `x402-buyer` `/status`,
   checks each `PurchaseRequest.spec.autoRefill` policy, signs a fresh batch
   when remaining auths are at or below the configured threshold, trims spent
   history from `spec.preSignedAuths`, and patches the CR. The controller then
   republishes the refreshed pool into `llm`.

## Architecture

```mermaid
flowchart LR
  subgraph Agent["Agent Namespace"]
    B["buy.py"]
    RS["remote-signer"]
    PR["PurchaseRequest"]
  end

  subgraph Runtime["llm Namespace"]
    C["serviceoffer-controller"]
    L["LiteLLM"]
    X["x402-buyer"]
  end

  S["Seller Endpoint"]

  B -->|"probe"| S
  B -->|"sign auths"| RS
  B -->|"create/update"| PR
  B -->|"process --all"| PR
  PR --> C
  C -->|"write config/auth pool"| X
  C -->|"publish paid/<model>"| L
  L -->|"paid/<model>"| X
  X -->|"402 retry with X-PAYMENT"| S
```

## Security Properties

- **Zero signer access**: The sidecar reads pre-signed auths from ConfigMaps — no remote-signer access
- **Bounded spending**: Max loss = N x price (where N = number of pre-signed auths)
- **Risk isolation**: If sidecar crashes, LiteLLM routes to other providers (Ollama, etc.) — inference unaffected
- **Single-use vouchers**: Each auth is consumed on-chain when settled — no replay

## Environment Variables

| Variable | Default | Description |
|----------|---------|-------------|
| `REMOTE_SIGNER_URL` | `http://remote-signer:9000` | Remote-signer REST API |
| `ERPC_URL` | `http://erpc.erpc.svc.cluster.local/rpc` | eRPC gateway base URL |
| `ERPC_NETWORK` | `base` | Default chain for balance queries |

## Constraints

- **Python stdlib only** — no pip install, no external packages
- **Requires remote-signer** — the agent needs a wallet (the default Hermes agent gets one; sub-agents need `obol agent new --create-wallet`)
- **Requires x402-buyer image** — `ghcr.io/obolnetwork/x402-buyer:latest` must be available in cluster
- **Static public interface** — purchased models are always addressed as `paid/<remote-model>`
- **Max 1000 auths per batch** — signing takes ~50s at 1000; this cap applies to both `buy` and each refill batch driven by `process --all`
- **Live state comes from the sidecar** — use `x402-buyer` `/status` via `status`, `list`, or `process --all`, not only `PurchaseRequest.status`
- **Auth pool is finite unless auto-refill is configured** — enable `autoRefill` on the CR and run `process --all` from a scheduler to keep it topped up

## Full Buy Flow (Discovery → Probe → Buy → Use)

This is the complete journey from discovering a seller to using purchased inference:

### Step 1: Discover sellers on-chain (use `discovery` skill)

```bash
# Search the ERC-8004 registry for recently registered agents
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/discovery/scripts/discovery.py search --chain base-sepolia

# Fetch a candidate's registration JSON to check x402Support and services
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/discovery/scripts/discovery.py uri <agent-id> --chain base-sepolia
```

Look for agents with `"x402Support": true` and a `"web"` service endpoint.

### Step 2: Probe the seller endpoint

```bash
# Send an unauthenticated request to get 402 pricing
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py probe <service-endpoint> --model <model-name>
```

This returns the seller's pricing: `payTo`, `network`, `price`, and `asset` (USDC contract).

### Step 3: Check balance and buy

```bash
# Check USDC balance
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py balance --chain base-sepolia

# Buy access (pre-sign auths, create PurchaseRequest, wait for controller reconciliation)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py buy <friendly-name> \
  --endpoint <service-endpoint> \
  --model <model-name> \
  --count 20
```

### Step 4: Use the purchased model

After buying, the model is available through LiteLLM as `paid/<model-name>`. Call it with your own LiteLLM key (`model.api_key` in your Hermes config):

```bash
LITELLM_KEY=$(python3 -c 'import yaml; print(yaml.safe_load(open("/data/.hermes/config.yaml"))["model"]["api_key"])')
curl -X POST http://litellm.llm.svc.cluster.local:4000/v1/chat/completions \
  -H "Authorization: Bearer $LITELLM_KEY" \
  -H "Content-Type: application/json" \
  -d '{"model": "paid/<model-name>", "messages": [{"role": "user", "content": "hello"}]}'
```

The `paid/` prefix routes through the x402-buyer sidecar, which transparently attaches payment headers.

### Step 5: Monitor purchases

```bash
# Check remaining auths
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py list

# Check one purchased upstream in detail
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py status <friendly-name>

# Reconcile auto-refill intent (what the heartbeat should run)
python3 ${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py process --all
```

Manual `refill` and `remove` commands are still not available in the current
controller-based path. `maintain` is now only a compatibility alias for
`process --all`.

## References

- `references/purchase-request-spec.md` — Full `PurchaseRequest` CRD field reference
- `references/x402-buyer-api.md` — Wire formats for 402 responses, X-PAYMENT headers, and sidecar config
- See also: `discovery` skill for finding sellers on the ERC-8004 registry
