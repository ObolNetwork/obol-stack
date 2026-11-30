# Getting Started with the Obol Stack

This guide walks you through installing the Obol Stack, starting a local Kubernetes cluster, testing LLM inference through the AI agent, and optionally monetizing your compute.

> [!IMPORTANT]
> The Obol Stack is alpha software. If you encounter an issue, please open a
> [GitHub issue](https://github.com/ObolNetwork/obol-stack/issues).

## Prerequisites

- **Docker** -- The stack runs a local Kubernetes cluster via [k3d](https://k3d.io), which requires Docker.
  - Linux: [Docker Engine](https://docs.docker.com/engine/install/)
  - macOS / Windows: [Docker Desktop](https://docs.docker.com/desktop/)
- **LLM access** -- Either:
  - **Ollama** (local) — let the installer install it (say yes at the prompt, or `OBOL_INSTALL_OLLAMA=true obolup.sh`), then pull a chat model (e.g. `ollama pull qwen3.5:4b`), **or**
    On Linux the installer runs Ollama as a sandboxed systemd service that listens on the Docker bridge only (e.g. `172.17.0.1:11434`), which the cluster reaches and other machines only reach with a deliberate route to it (a firewall rule on port 11434 still helps); the `ollama` CLI then needs `export OLLAMA_HOST=172.17.0.1:11434` (the installer prints the exact line and offers to add it to your shell profile; when it can't ask, it repeats the line at the end of its output, and `obol doctor` shows it under the Ollama check while your shell has no `OLLAMA_HOST`). On macOS it installs the signed Ollama.app with its defaults.
  - **Cloud / custom** — after `stack up`, run `obol model setup` (OpenRouter, Anthropic, OpenAI, Venice, custom vLLM, …).
- **Foundry** (optional) -- For on-chain payment testing. Install from [getfoundry.sh](https://getfoundry.sh).
- **Go 1.27+** (development mode only) -- For building from source.

> [!IMPORTANT]
> Declining the installer’s Ollama prompt **without** later configuring a model means **no LiteLLM models**, so `stack up` **skips the default Hermes agent**. Fix with:
> ```bash
> obol model setup
> obol agent init
> ```

## Install

Run the bootstrap installer:

```bash
curl -fsSL https://stack.obol.org | bash
```

Pin a current release (see [GitHub releases](https://github.com/ObolNetwork/obol-stack/releases)):

```bash
curl -fsSL https://stack.obol.org/v0.15.0 | bash
```

This installs the `obol` CLI and all required tools (kubectl, helm, k3d, helmfile, k9s) to `~/.local/bin/`, and tries to add `127.0.0.1 obol.stack` to `/etc/hosts`.

### If `/etc/hosts` cannot be updated

The installer prints the manual hosts line and still completes. Resume:

```bash
echo "127.0.0.1 obol.stack" | sudo tee -a /etc/hosts
obol stack init
obol stack up
obol agent init   # if Hermes was skipped (no model configured yet)
```

`obol stack up` will attempt hosts again (including agent hostnames). A failed write is a **warning** — the cluster still starts. For automation without a sudo prompt, set `OBOL_NONINTERACTIVE=true` (hosts update fails fast unless sudo is already cached / NOPASSWD).

> [!TIP]
> **Development mode** -- Contributors working from source can use:
> ```bash
> OBOL_DEVELOPMENT=true ./obolup.sh
> ```
> This creates a `.workspace/` directory with a `go run` wrapper, so code changes are reflected immediately.
> See [CONTRIBUTING.md](../CONTRIBUTING.md) for details.

## Step 1 -- Initialize and Start

```bash
obol stack init
obol stack up
```

`stack init` generates a unique stack ID (e.g., `vast-flounder`) and writes cluster configuration to `~/.config/obol/`.

`stack up` creates a local k3d cluster, deploys infrastructure, configures **LiteLLM**, and (when a model is available) deploys the default **Hermes** agent with an Ethereum wallet. The **Cloudflare tunnel stays dormant** until you sell something (`obol sell …`) or run `obol tunnel restart` / `obol tunnel setup`.

On first run, `stack up` will:
1. Create the k3d cluster
2. Deploy infrastructure (Traefik, monitoring, LiteLLM gateway, etc.)
3. Build and import local-dev images (development mode only)
4. Deploy a default Hermes agent with embedded Obol skills **if** LiteLLM has a model
5. Generate an Ethereum signing wallet for the agent
6. Leave the public tunnel dormant (or restore a previously configured permanent tunnel)

## Step 2 -- Verify the Cluster

```bash
obol kubectl get pods -A
```

All pods should show `Running` or `Completed` within ~2 minutes:

| Component | Namespace | Description |
|-----------|-----------|-------------|
| **Traefik** | `traefik` | Gateway API ingress controller |
| **Cloudflared** | `traefik` | Tunnel connector chart (often 0 replicas until first sell / `tunnel restart`) |
| **LiteLLM** | `llm` | OpenAI-compatible LLM gateway (Ollama, cloud providers, custom endpoints) |
| **eRPC** | `erpc` | Unified RPC load balancer |
| **Frontend** | `obol-frontend` | Web UI — local only, `Host: obol.stack` |
| **Monitoring** | `monitoring` | Prometheus + kube-prometheus-stack |
| **Reloader** | `reloader` | Auto-restarts workloads on config changes |
| **x402 Gateway** | `x402` | Shared seller-owned payment gateway for priced HTTP routes |
| **Hermes** | `hermes-obol-agent` | Default AI agent with Ethereum wallet (if a model was configured) |
| **Remote Signer** | `hermes-obol-agent` | Ethereum transaction signing service |

### Local URLs (important)

Open the frontend at:

```text
http://obol.stack:8080
```

Use the **`obol.stack` hostname**, not `localhost`. Traefik matches `Host: obol.stack` for the frontend and eRPC. **`http://localhost:8080` returns 404** even when the stack is healthy.

- On many Mac setups port **8080** is the reliable mapping; port 80 may need root or be disabled in `k3d.yaml`.
- Hermes dashboard (separate host): `http://obol-agent.obol.stack` (add `:8080` if that is your ingress). Login username `obol`, password from `obol agent auth obol-agent`.

The Hermes agent dashboard is separate from the frontend. Open the pretty host
(edge-redirects to the password form — see
[Hermes dashboard login](guides/hermes-dashboard-login.md)):

```
http://obol-agent.obol.stack
```

Username `obol`, password from `obol agent auth obol-agent`.

## Step 3 -- Test LLM Inference

The stack routes all LLM requests through LiteLLM, an OpenAI-compatible gateway (host Ollama when present, or cloud / custom endpoints from `obol model setup`).

### 3a. Verify Ollama has models

```bash
curl -s http://localhost:11434/api/tags | python3 -m json.tool
```

If you don't have a model yet, pull one:

```bash
ollama pull qwen3.5:9b    # Validated baseline, ~6.6 GB
# Or a smaller model for quick testing:
ollama pull qwen3.5:4b    # ~3.4 GB
```

### 3b. Verify LiteLLM can reach Ollama

```bash
obol kubectl run -n llm ollama-test --rm -it --restart=Never \
  --image=curlimages/curl -- \
  curl -s http://ollama.llm.svc.cluster.local:11434/api/tags
```

You should see the same model list as on the host.

### 3c. Test inference through LiteLLM

Port-forward the LiteLLM service and send a request:

```bash
obol kubectl port-forward -n llm svc/litellm 8001:4000 &
PF_PID=$!
sleep 3

curl -s --max-time 120 -X POST http://localhost:8001/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{"model":"qwen3.5:35b","messages":[{"role":"user","content":"What is 2+2? Answer with just the number."}],"max_tokens":50,"stream":false}' \
  | python3 -m json.tool

kill $PF_PID
```

Replace `qwen3.5:35b` with your model name.

> [!NOTE]
> The first request may be slow while the model loads into GPU memory.

### 3d. Test tool-call passthrough

LiteLLM preserves tool calls from capable models. Verify with:

```bash
obol kubectl port-forward -n llm svc/litellm 8001:4000 &
PF_PID=$!
sleep 3

curl -s --max-time 120 -X POST http://localhost:8001/v1/chat/completions \
  -H "Content-Type: application/json" \
  -d '{
    "model":"qwen3.5:35b",
    "messages":[{"role":"user","content":"What is the weather in London?"}],
    "tools":[{"type":"function","function":{"name":"get_weather","description":"Get current weather","parameters":{"type":"object","properties":{"location":{"type":"string"}},"required":["location"]}}}],
    "max_tokens":100,"stream":false
  }' | python3 -m json.tool

kill $PF_PID
```

A successful response contains `tool_calls` with `get_weather` and `{"location":"London"}`.

## Step 4 -- Deploy the AI Agent

The default Hermes instance is created during `stack up`. Apply the agent-specific reconciliation capabilities with:

```bash
obol agent init
```

The default `obol-agent` instance includes:
- A unique Ethereum signing wallet
- RBAC permissions to manage ServiceOffers and Kubernetes resources
- Hermes routed through LiteLLM for model access

List all agent instances:

```bash
obol agent list
```

## Step 5 -- Test Agent Inference

Get the gateway token for your agent instance:

```bash
# For the default instance
obol agent auth

# For obol-agent
obol agent auth obol-agent
```

Test inference through the agent gateway:

```bash
TOKEN=$(obol agent auth obol-agent)

obol kubectl port-forward -n hermes-obol-agent svc/hermes 8642:8642 &
PF_PID=$!
sleep 3

curl -s --max-time 120 -X POST http://localhost:8642/v1/chat/completions \
  -H "Content-Type: application/json" \
  -H "Authorization: Bearer $TOKEN" \
  -d '{"model":"qwen3.5:35b","messages":[{"role":"user","content":"What is 2+2?"}],"max_tokens":50,"stream":false}' \
  | python3 -m json.tool

kill $PF_PID
```

This confirms the full inference chain: **Hermes → LiteLLM → Ollama**.

## Step 6 -- Deploy a Blockchain Network

Network deployment is two stages: **install** saves configuration, **sync** deploys it.

```bash
# Installed deployments, installable types and remote RPCs
obol network list

# Generate configuration (nothing deployed yet)
obol network install ethereum --network=hoodi --id demo

# Deploy to the cluster
obol network sync ethereum/demo
```

This creates the `ethereum-demo` namespace with an execution client (reth) and a consensus client (lighthouse).

### Full vs archive mode

`obol network install ethereum` defaults to `--mode=full`, which prunes
historical state and needs ~500 GB on mainnet (~100 GB on testnets). Pass
`--mode=archive` if you need to replay state across history (block
explorers, historical `eth_call`, indexers); archive nodes hold the full
state trie and grow to ~4 TB+ on mainnet.

```bash
# Default: pruned full node
obol network install ethereum --network=mainnet

# Archive node for state replay (requires ~4-5 TB free)
obol network install ethereum --network=mainnet --mode=archive
```

When `--mode` is omitted on a TTY, the installer prompts. The disk-space
preflight warns when the data directory has less free disk than the
chosen mode is likely to need.

### Partial archive (`--since`)

A full mainnet archive from genesis is ~4 TB+, but most archive use cases
(indexers, recent-state replay) only need history back to a known point.
`--since` keeps an archive bounded — reth gets the right `--prune.*`
flags wired through the chart:

```bash
# Archive back to the merge (Sep 2022, ~1.5 TB)
obol network install ethereum --network=mainnet --mode=archive --since=merge

# Archive back to Cancun (Mar 2024, ~800 GB)
obol network install ethereum --network=mainnet --mode=archive --since=cancun

# Archive of the last 365 days (~600 GB)
obol network install ethereum --network=mainnet --mode=archive --since=365d

# Archive from a specific block forward
obol network install ethereum --network=mainnet --mode=archive --since=22500000
```

Accepted `--since` values:

| Form | Example | Meaning |
|---|---|---|
| EL fork name | `merge`, `shanghai`, `cancun`, `prague`, `osaka` | Prune state before that mainnet hardfork |
| Duration | `365d`, `1y`, `6mo` | Keep last N blocks (~12s slot rate) |
| Block number | `22500000` | Prune state before that block |
| `genesis` / `all` | `genesis` | Full archive from genesis |

When `--mode=archive` is set without `--since` on a TTY, the installer
shows an interactive picker. On non-TTY (scripts, CI), the default is
`all history`. `--since` is currently fine-tuned for **reth**; other
execution clients fall back to their chart-default behavior with a warning.

Fork-name presets reference mainnet block numbers — use a raw block
number or a duration on testnets.

Execution and consensus client metrics are scraped by the stack's Prometheus.

### Check sync progress

```bash
obol network status                 # eRPC + every installed node
obol network status ethereum/demo   # one node
obol -o json network status ethereum/demo
```

For each ethereum deployment this prints pod state, the execution client's
`eth_syncing` / head block / peers / version, the beacon node's
`/eth/v1/node/syncing` (head slot, sync distance, optimistic, `el_offline`) /
peers / version, and a one-line verdict such as
`synced`, `syncing` (with a percentage or distance), `el_offline` or
`unreachable`. It also shows the node's data size and the free disk space.

In a terminal the report appears straight away and fills in as each check
answers; the data size can take a few seconds on a large node, so it shows
`measuring…` until it is in. Sizes are cached for five minutes, so the next
run shows them at once. An older cached size is shown with its age, e.g.
`exec 96 GiB · cons 50 GiB (2h ago, refreshing in the background)`, while a
new measurement runs. JSON (`-o json`) and piped output wait for every check
and print once; the JSON `storage` object carries `measured_at`.

The node APIs are reached through short-lived port-forwards;
they are not published on `obol.stack`. To query them yourself:

```bash
obol network expose ethereum/demo --execution &
curl -s http://127.0.0.1:8545 -X POST -H 'Content-Type: application/json' \
  -d '{"jsonrpc":"2.0","method":"eth_chainId","params":[],"id":1}'
```

A stopped node (`obol network stop`) shows since when it has been down and
roughly how many slots behind it will be when started again.

### Use the node from Docker containers

`obol network expose` forwards a node's beacon API (`--beacon`, port 5052) and
execution JSON-RPC (`--execution`, port 8545) to a local address, in the
foreground, until Ctrl-C. It reconnects when a pod restarts. The engine API
is never exposed.

```bash
# Docker Desktop: containers reach 127.0.0.1 as host.docker.internal
obol network expose ethereum/demo --beacon
#   charon --beacon-node-endpoints=http://host.docker.internal:5052

# Linux: bind the docker0 bridge address and use it from the container
obol network expose ethereum/demo --beacon --bind 172.17.0.1 --beacon-port 15052
#   charon --beacon-node-endpoints=http://172.17.0.1:15052
```

`--bind` accepts loopback and private addresses. The node APIs have no
authentication, so binding anything else (including `0.0.0.0`) needs
`--allow-public`.

### Upgrades and your own image tags

`obol network sync` renders each deployment from the network files built into
your `obol`, so a new `obol` brings new client versions and template fixes.
Hand changes to the cluster (`obol kubectl set image …`) are reverted;
sync names any image it is about to replace. To keep your own settings, put
them in `overrides.yaml` next to the deployment's `values.yaml`
(`~/.config/obol/networks/ethereum/<id>/overrides.yaml`). It is merged last
into the node's chart values and kept across upgrades:

```yaml
# Pin Silver to a specific release
silver:
  image:
    tag: v0.1.0-alpha.23
```

Some upgrades cannot reuse the existing data. Silver changed its storage
format in v0.1.0-alpha.18, so moving a Silver node from an older release
needs a fresh checkpoint sync. Sync detects this, prints the steps and asks
first; without a terminal it needs `--yes`. It never deletes data itself:

```bash
obol network stop ethereum/demo
obol network sync ethereum/demo --yes   # new image, still stopped
sudo find ~/.local/share/obol/ethereum-demo/consensus-silver-hoodi -mindepth 1 -delete
obol network start ethereum/demo        # Silver checkpoint-syncs from scratch
```

(Sync prints the exact data path for your deployment.)

> [!NOTE]
> A StatefulSet does not roll a pod that never became Ready, so a client that
> was crash-looping before the upgrade would keep the old spec. `obol network
> sync` handles this: after up to a minute it deletes such pods (never Ready
> ones) so they are recreated from the new spec; their data is kept. If you
> applied a change some other way, delete the pod yourself, e.g.
> `obol kubectl -n ethereum-demo delete pod ethereum-beacon-0`.

`obol doctor` warns when a node's client keeps restarting (3 or more
restarts, the last one within 24 hours) and prints the
`obol kubectl … logs --previous` command that shows why.

### Silver (alpha consensus client)

Silver is an alpha client. Notes for running it in the stack:

- Its beacon API only answers requests whose `Host` is an IP address,
  `localhost`, or one of the names the stack configures: the
  `ethereum-beacon` service names of the deployment and
  `host.docker.internal`. Other names get `403 host not allowed`; add them in
  `overrides.yaml` if you need them:

  ```yaml
  silver:
    config: |
      beacon_api_allowed_hosts = ["ethereum-beacon", "ethereum-beacon.ethereum-demo", "ethereum-beacon.ethereum-demo.svc", "ethereum-beacon.ethereum-demo.svc.cluster.local", "host.docker.internal", "my-name"]
      metrics.enabled = true
      metrics.bind = "0.0.0.0:5054"
  ```

  (`config` replaces the whole block, so repeat the stack's lines.)
- Its metrics are on port 5054, not on the API port; the stack scrapes them
  there.
- If Silver misbehaves, run a second node with the default consensus client
  next to it. It gets its own namespace and data:

  ```bash
  obol network install ethereum --network hoodi --consensus-client lighthouse --id hoodi-lighthouse
  obol network sync ethereum/hoodi-lighthouse
  ```

  In this release only Besu and Silver schedule Hoodi's Gloas/Amsterdam fork
  (2026-12-15 19:12 UTC). A reth + Lighthouse node leaves the chain at the
  fork unless you upgrade to a stack release with fork-ready clients first.

## Stack Lifecycle

```bash
# Stop the cluster (preserves config and data)
obol stack down

# Restart
obol stack up

# Full cleanup (removes cluster, config, and data)
obol stack purge --force
```

> [!WARNING]
> `--force` is required to remove persistent volumes owned by root.

## Managing Networks

```bash
# Run multiple instances of the same network
obol network install ethereum --network=mainnet --id prod
obol network sync ethereum/prod

# Delete a deployment
obol network delete ethereum/demo
```

## Key URLs

| Endpoint | URL |
|----------|-----|
| Frontend | http://obol.stack/ |
| Ethereum node status | `obol network status ethereum/{id}` (node APIs are in-cluster only: `ethereum-execution.ethereum-{id}.svc:8545`, `ethereum-beacon.ethereum-{id}.svc:5052`) |
| eRPC | http://obol.stack/rpc |
| Cloudflare Tunnel | Run `obol tunnel status` to get the public URL |

Replace `{id}` with your deployment ID (e.g., `demo`, `prod`).

## Next Steps

- **Monetize your inference** -- See [How to Monetize Your Inference](guides/monetize-inference.md) for payment-gated LLM endpoints with x402.
- **Explore the cluster** -- Run `obol k9s` for an interactive terminal UI.
- **Configure cloud LLM providers** -- Run `obol model setup` to add Anthropic or OpenAI through LiteLLM.
- **Check the full architecture** -- See [README.md](../README.md) for detailed architecture documentation.
- **Contribute** -- See [CONTRIBUTING.md](../CONTRIBUTING.md) for development mode setup and adding new networks.
