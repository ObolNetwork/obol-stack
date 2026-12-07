## Project Overview

Obol Stack: AI agents running decentralised infra locally. k3d cluster + Hermes default agent + blockchain networks + payment-gated inference (x402) + Cloudflare tunnels. CLI: `github.com/urfave/cli/v3`.

## Conventions

- **Commits**: Conventional commits — `feat:`, `fix:`, `docs:`, `test:`, `chore:`, `security:` with optional scope.
- **Branches**: `feat/`, `fix/`, `research/`, `docs/`, `chore/` prefixes.
- **GitHub branch policy**: NEVER push `codex/`-prefixed branches to GitHub; rename to a non-codex prefix first.
- **Architecture reference**: `@.claude/skills/obol-stack-dev/SKILL.md` (invoke via `/obol-stack-dev`).
- **Review scope**: No broad/vague boundaries. State exact files, invariants, expected evidence. Prefer concrete checks ("controller cannot access signer/Secrets", "agent write RBAC is namespace-scoped", "flow uses real obol CLI path") over generic "review architecture".
- **Planning vs user docs**: `plans/` -> implementation plans, design notes, retrospectives. `docs/` -> durable user-facing docs. Don't mix.
- **Release descriptions**: Use `.github/release-template.md`. The release workflow creates a draft with generated notes; rewrite the narrative body from the template. Keep generated `What's Changed`, `New Contributors`, and `Full Changelog` sections at the bottom. NEVER include private keys, seed phrases, passwords, hostnames, personal paths, or raw bearer tokens.

## Build, Test, Run

```bash
just build                                    # build with version info
go build -o .workspace/bin/obol ./cmd/obol    # build to .workspace/bin/obol
go build ./...                                # check compilation
go test ./...                                 # all unit tests
go test -v -run 'TestName' ./internal/pkg/    # single test

# Integration tests (//go:build integration; skip when prerequisites missing)
# Requires running cluster + host Ollama
export OBOL_DEVELOPMENT=true OBOL_CONFIG_DIR=$(pwd)/.workspace/config OBOL_BIN_DIR=$(pwd)/.workspace/bin OBOL_DATA_DIR=$(pwd)/.workspace/data
go build -o .workspace/bin/obol ./cmd/obol    # MUST rebuild after code changes
go test -tags integration -v -timeout 15m ./internal/stack/ ./internal/x402/ ./internal/agentcrd/
# Reuse worktree cluster: export OBOL_CONFIG_DIR=<worktree>/.workspace/config
# The paid commerce loop is covered by the release-gate flows (11/13/14), not Go tests.

# Release-gate buyer/seller smoke — needs OBOL_LLM_ENDPOINT → OpenAI-compatible vLLM/llama.cpp
RELEASE_SMOKE_INCLUDE_OBOL=true RELEASE_SMOKE_INCLUDE_OBOL_FORK=true \
  OBOL_LLM_ENDPOINT=http://127.0.0.1:8000/v1 OBOL_LLM_MODEL=qwen36-deep \
  bash flows/release-smoke.sh

just up    # obol stack init → up
just down  # obol stack down → purge
just clean # rm -rf bin/ .workspace/bin/

OBOL_DEVELOPMENT=true ./obolup.sh  # one-time dev setup (uses .workspace/, go run wrapper)
```

Integration tests use `//go:build integration`; skip when prerequisites missing.

## Architecture

**Two parts**: `obolup.sh` (bootstrap installer, pinned deps) + `obol` CLI (Go binary, all management).

**Design**: Deployment-centric (unique namespaces via petnames), local-first (k3d), XDG-compliant, two-stage templating (CLI flags -> Go templates -> Helmfile -> K8s).

**Routing**: Traefik + Kubernetes Gateway API. GatewayClass `traefik`, Gateway `traefik-gateway` in `traefik` ns.

| Visibility | Hostnames | Route | Backend |
|---|---|---|---|
| Local only | `["obol.stack"]` | `/` | frontend (obol-frontend ns) |
| Local only | `["obol.stack"]` | `/rpc` | eRPC (erpc ns) |
| Local only | `["obol.stack"]` | `/grafana` | Grafana (monitoring ns; anonymous Viewer, dashboards + deep-link uids in `docs/observability.md`) |
| Public (tunnel) | none | `/services/<name>/*` | x402 ForwardAuth -> upstream |
| Public (tunnel) | none | `/.well-known/agent-registration.json` | ERC-8004 httpd |
| Public (tunnel) | none | `/skill.md` | service catalog |
| Public (tunnel) | none | `/api/services.json` | service catalog JSON feed (`displayName`, `tagline`, `logoUrl`, `theme`, `themeVars`, `faviconUrl`, `ogImageUrl`, `description(+Html)`, `customCss`, `services[]`) |
| Public (tunnel) | none | `/.well-known/x402` | aggregate x402 discovery fallback (AgentCash/x402scan-style crawlers that don't parse `/openapi.json`'s `x-payment-info`) |
| Public (tunnel) | tunnel hostname only | `/` | storefront landing page (Next.js) |

**NEVER remove hostname restrictions from frontend, eRPC or Grafana HTTPRoutes** (guarded by `internal/embed/embed_httproute_hostnames_test.go`) — exposing the frontend/RPC to the public internet is a critical security flaw.

**Config**: `Config{ConfigDir, BinDir, DataDir, StateDir}` (`internal/config/config.go:9`). Precedence: `OBOL_CONFIG_DIR` > dev mode (`.workspace/config`) > `XDG_CONFIG_HOME/obol` (falls back to `~/.config/obol`). `OBOL_DEVELOPMENT=true` -> `.workspace/` dirs. Internal obol operations always use `$OBOL_CONFIG_DIR/kubeconfig.yaml`; so do passthroughs, overriding an ambient `KUBECONFIG` (only an explicit `--kubeconfig` arg opts out; see Passthrough bullet below).


## CLI Commands

```
obol                (root help is generated: each top-level command has a Category — see cmd/obol/help.go)
├── stack           init, up, down, purge, export, import
├── agent           init, new, sync, setup, auth, list, delete, update
│   ├── skills      list [--available], add, remove (opt-in skills from ObolNetwork/skills)
│   └── wallet      address, list, backup, restore
├── wallet          import
├── hermes          passthrough (SkipFlagParsing) → native hermes CLI (`obol hermes --help` = obol help, `obol hermes -- --help` = native; `--agent X` only as first arg, or `OBOL_AGENT`)
│                   Token retrieval moved to `obol agent auth`
├── sell            inference, http, mcp, agent, demo, list, status, test, stop, update, delete, pricing, register, identity, info, resume
├── buy             inference
├── model           setup (has sub: custom), status, token, sync, pull, list, prefer, discover, remove
├── network         list, install, sync, delete, stop, start, add, remove, status, expose, erpc (set, status, reset)
├── app             install, sync, upgrade, list, delete, secret (set, list)
├── tunnel          status, setup, hostname (list, add, remove), restart, stop, delete, logs
├── kubectl/helm/helmfile/k9s   Passthrough (KUBECONFIG pinned to stack unless --kubeconfig, exec'd; completion delegated to `<tool> __complete`)
├── env             Shell exports: KUBECONFIG + PATH with obol bin dir (`eval "$(obol env)"`, --shell sh|bash|zsh|fish|pwsh, --unset)
├── doctor          Health checks with exact fixes (host, tools, stack, services, tunnel, wallets); --fix (safe repairs only), --offline, --strict, -o json
├── update          Helm + pinned tools + CLI version check (--json)
├── upgrade         Install/upgrade pinned tools, then chart upgrades (--tools-only, --defaults-only, --pinned, --major)
├── version
└── completion      bash|zsh|fish|pwsh shell completion script
```

- **Removed in v0.16**: OpenClaw (`obol openclaw …`, `--runtime openclaw` now errors with the migration hint), `obol domain`, `obol tunnel login` / `tunnel setup --management local`. `obol stack up` warns about leftover `openclaw-*` namespaces with their keystore/password paths (`internal/stack/openclaw_leftover.go`); a v0.15 OpenClaw wallet backup still restores into Hermes (`hermes.TestRestoreWalletCmd_MigratesOpenClawBackup`). An existing locally-managed tunnel is still restored on `stack up` (with a migrate warning) but can't add hostnames (`internal/tunnel/local_managed.go`). The `openclaw-monetize-*` ClusterRoles and `openclaw-resource-guard` policy keep their names (Hermes uses them; renaming would be an RBAC migration).
- **CLI conventions** (enforced by `cmd/obol/cli_tree_test.go`): global flags are `--verbose`, `--quiet/-q`, `--output/-o human|json` (persistent; env `OBOL_OUTPUT`; JSON on stdout, diagnostics on stderr; prompts return their default under JSON, non-TTY or `OBOL_NONINTERACTIVE=true`; never redefine them, or `-h`/`-v`, on a subcommand — use `--file` for output paths); no backticks in flag Usage (urfave renders them as a value placeholder); command Usage has no trailing period; new top-level commands need an entry in `topLevelCategories` (help.go). Unknown subcommands print "did you mean" (`internal/ui/suggest.go`) and exit 2. JSON list output must be `[]`, never `null`. `NO_COLOR` disables color (`internal/ui/color.go`).
- `buy inference [<seller-url>]`: positional seller URL (default `https://inference.v1337.org/`). Walks `/api/services.json`, auto-resolves model + token from the catalog asset, prompts in a TTY (auto-top-up Y/N → count with cost preview → confirm), and pre-signs via the agent's remote signer. `--agent X` pays from X AND switches X's hermes-config to `paid/<model>` in-pod (no global model_list reorder); `--set-default` promotes globally + syncs every agent. `--cost-cap` bounds future top-ups against price hikes (reconcile loop re-probes seller pricing). Identity verification is opt-in via `--expected-agent-id`.
- `app` (`internal/app`, guide `docs/guides/apps.md`): deployment dir `applications/<name>/<id>/` = `helmfile.yaml` (authoritative release name/namespace; never regenerated by sync/delete) + `values.yaml` + `obol-app.yaml` (`AppMeta`: release, valuesMode, syncedRevision). Namespace defaults to `<name>-<id>` (`--namespace`; DNS-1123, stack namespaces refused by `ValidateNamespace`); release defaults to `<name>-<id>` for new installs (`--release`), pre-v0.19 apps (no `obol-app.yaml`, `Legacy()`) keep `<name>` or whatever their helmfile says, `install --force` keeps the existing release. `repo/chart` resolves local `helm repo list` alias → built-in `obol` (`ObolChartRepoURL`) → ArtifactHub (`charon/dv-pod` still works). Local charts (`localchart.go`): a ref starting with `.`/`/`/`~` is always a path (missing → error, never a repo lookup), a bare existing `*.tgz` too; `charts/x` stays repo/chart (install hints `./charts/x` when that dir exists). Dir must hold `Chart.yaml`; a `.tgz` is read in-process (tar slip/absolute/link/multi-top-dir entries refused, size caps); root symlinks resolved, Chart.yaml/example reads never leave the root. Name/version always from Chart.yaml (default app name; `--version` must equal it). helmfile.yaml `chart: "/abs/path"` (JSON-quoted), no `version:`/`repositories:`; `obol-app.yaml` `chartSource: local` + `chartPath`; `loadAppMeta` also treats a helmfile `chart:` path (hand-edited) as local and never derives ChartName from the dir name. Sync/upgrade re-read Chart.yaml (missing path → error naming it; `ResumeAll` warns + skips), a chart DIRECTORY is never synced in place (helmfile's `helm dependency build` would write Chart.lock/charts/ into the source): `stageLocalChart` (`chartcopy.go`) copies it on every sync to `<deploy>/.chart/<name>/` (temp dir + rename swap; regular files/dirs only, symlinks followed only inside the root, `.git` skipped, 512 MiB cap; skipped dangling/outside links are named in a sync warning (`warnSkippedChartLinks`) that points at `obol helm upgrade --install … -f <deploy>/values.yaml` for charts that need them and says obol app then sees drift; relative `file://../x` deps copied at the same relative spot so Chart.lock's digest still matches) and helmfile runs on a generated `.helmfile.sync.yaml` (helmfile.yaml with releases[0].chart → the copy, removed after) — helmfile.yaml keeps the source path; `.tgz` charts aren't copied. sync prints `dv-pod 0.24.0 (local: /path)`; `list` (only `ListInstanceIDs` dirs, i.e. with values.yaml, so `hermes/<id>` is skipped) shows a local chart's DEPLOYED version (`fillDeployedVersions`: `helm history --max 1` per release via `runToolContext`, concurrent, killed after `listHelmTimeout` 3s total; else `syncedChartVersion` from obol-app.yaml; else the source version) plus `, source now X` when Chart.yaml differs; `app list -o json` = `[]AppListEntry` (source/path/version = Chart.yaml, `deployed_version`). `upgrade` on a local app: `--version` optional (must equal Chart.yaml), reports helm's deployed ChartVersion → Chart.yaml version (one-line downgrade note when lower, `isDowngrade` via `tools.CompareVersions`; also for repo `--version`; after a downgrade the closing line drops "New chart settings"), no helmfile edit; repo apps still need `--version`. Sell-hint deny list checks the CURRENT Chart.yaml name of local charts (unreadable → no hint). values.yaml = overrides only (header points at `helm show values`), seeded from the chart's `values-examples/obol-stack.yaml` when packaged; all writes are yaml.v3 Node round-trips with number-like strings (`0x…`) double-quoted (`quoteAmbiguousStrings`). Sync: drift check BEFORE `--values/--set` are merged (`checkDrift`: live revision > `syncedRevision` → refuse w/o `--force`, naming differing keys only; release exists but never synced → foreign, refuse; legacy → warn + adopt); records the revision after every sync (also failed), from `ExecConfig.AfterRun` right after helmfile exits and before any output, with `ui.SurviveBrokenPipe` for the rest of the sync (a `| head` can't leave a false drift); warns on stale full-default values when the chart version moves and on bare long hex. `app upgrade --version` (repo charts) sets releases[0].version in helmfile.yaml (node edit), warns on full-default values, syncs; a drift refusal (`ErrDrift`) restores helmfile.yaml. Install refuses an unmanaged same-name release unless `--adopt` (with `--namespace`/`--release` for pre-v0.19 `obol helm` dv-pods). Delete never deletes a namespace holding other helm releases. Delete: PVCs or key-material Secrets (names/types/keys via go-template, never values) or a failed check → only `helm uninstall`, keep namespace/PVCs/Secrets/config; `--delete-data` (TTY: type `<app>/<id>`; else `--yes`); `--yes` skips the prompt for every delete (and confirms `--delete-data`); `--force` is a prompt-only alias that never confirms `--delete-data`. `app secret set <app>[/<id>] <name> --from-env-file|--from-file key=path`: files read in-process, manifest on kubectl stdin (SSA, field manager `obol-app`), values never printed. Sell hints skip validator/signer charts and Services exposing 3600/3610/3620/3630/3640/5051/5052/5054/5062/7500/8545/8546/8551/9000/9001/30303 (`sellhint.go`). After a successful sync, `rollout.Unstick` with `InitOnly` replaces StatefulSet pods on an old revision that are still in Init (condition `Initialized=False`, so no main container such as charon or a VC has started; a running-but-unready pod is never touched), e.g. a dv-pod parked waiting for its DKG whose values changed. Every helm/kubectl call goes through `runTool` (`runner.go`), faked in tests.
- `agent auth` (alias `token`): `--runtime [hermes|all]`, `--regenerate`; positional `[instance-name]` defaults to stack-managed agent. Replaces legacy `hermes token`.
- `agent new` (alias `onboard`): CRD-declared sub-agent via `--model`, `--skills`, `--objective`, `--create-wallet`. Without positional name, falls back to legacy host-rendered Hermes onboard.
- `network install` has dynamic subcommands (one per supported chain; `--help` to list). `network sync [<network>/<id>]` with `--all`. `network list` shows installed deployments (type/id, network, EL/CL client, mode; read from each `values.yaml`, works offline; JSON `deployments[]` plus the legacy `local_nodes` = installable types). `network status [<network>/<id>]` = eRPC health + per-ethereum-deployment pods, EL (`eth_syncing`, head, `net_peerCount`, `web3_clientVersion`), CL (`/eth/v1/node/syncing|peer_count|version`) and a verdict (`synced|syncing|waiting|degraded|el_offline|unreachable|not_deployed`); reached via short-lived `kubectl port-forward svc/...` on the stack kubeconfig (`kubectl.PortForward`, `internal/network/nodestatus.go`) — there is NO obol.stack route to the node APIs. `--no-probe` skips live probes. Layout (`cmd/obol/network_status.go`): eRPC table per chain with local/remote upstreams and SERVING NOW (one `eth_blockNumber` per chain through a port-forward to `svc/erpc`, reading `X-Erpc-Upstreams`), per-node reth pipeline stages (`internal/network/stages.go`; progress from the Execution stage), Lighthouse sync states + backfill, pod problems once as state+cause+hint (`problems.go`), data size (host walk of `<DataDir>/<ns>/{execution,consensus}-*`; dirs it can't read, i.e. owned by the clients' uids, are measured with one read-only `docker exec k3d-obol-stack-<id>-server-0 timeout -k 5 <secs> du -sk -- /data/…` with argv paths (no shell), k3d backend only, `storage_node.go`: 20s bound for interactive calls, a caller's longer deadline kept (refreshers: `SizeRefreshBound`), and `<secs>` = that deadline so the du in the node ends with it (docker exec doesn't stop it on Ctrl-C; GNU `timeout` from the k3s image's coreutils, bare `du` if missing; exit 124/137 or the deadline = `errSizeTimedOut`); still unreadable → `unknown`), Grafana link. Complete size measurements persist in `<StateDir>/network/sizes.json` (`SizeCache`, `internal/network/sizecache.go`: per namespace + data path, `measured_at`, written via `fsutil.WriteSecret`, entries > 7d pruned/ignored; partial or failed measurements never stored or overwrite a good one); one-shot reuses a size < 5 min old (`SizeFreshTTL`) without `du`, `--watch` re-measures every minute (`SizeWatchTTL`) in the background (`SizeBackground`: ticks show the last size marked stale, single-flight per namespace; the refresh is bounded by `SizeRefreshBound`, not the 20s du cap, except the very first measurement with nothing to show). A failed/partial measurement never replaces the good size: it is shown as `(1m ago, refresh timed out)` / `refresh incomplete` (`StorageStatus.RefreshFailed`, `json:"-"`) and retried after 15s, doubling up to the TTL (`retryAfter`). `Gather` takes `StatusOptions.OnUpdate` (snapshot per finished part: eRPC, a node's pods/EL/CL + verdict, its free space, its size; parts not in yet carry `Pending` (`json:"-"`); called under Gather's lock, latest-wins handoff). One-shot human output on a real terminal (`canDrawLive`: TTY, not JSON/quiet/NO_COLOR, TERM not dumb, known size; `cmd/obol/network_status_live.go`) draws the first frame at once and redraws in place on updates + a 100ms spinner (`⠹ checking…`, `Data  ⠹ measuring… · 1.2 TiB free`, `exec 96 GiB · cons 50 GiB (2h ago, ⠹ refreshing…)`), static final frame; a frame taller than the terminal is erased and replaced by one static line (`overflowNotice`: `Checking network status (measuring data sizes)…`) until the final frame erases it and prints once; Ctrl-C restores the cursor, exit 130. With only a stale size it waits ≤3s (`SizeStaleWait`) for the refresh, else finishes with `(2h ago, refreshing in the background)` and starts a detached `obol -q network status --refresh-sizes [<arg>]` (hidden flag; Setsid, no stdio, lock `sizes.json.refresh`, 90s expiry; no cluster check) that writes the cache for the next run. JSON, pipes, NO_COLOR: wait, print once, exit 3 rules; use a fresh cached size else measure (a failed measurement over an older size shows `(2h ago, refresh incomplete|timed out)` there too); JSON storage adds `measured_at` and `stale` (an older complete size used because a new measurement failed). `--watch` first tick fills in progressively, later ticks redraw only complete reports. Exit 3 when a node is degraded/el_offline/unreachable/not_deployed. A beacon node syncing with 0 peers is `degraded` (stalled; its 206 health still passes readiness), and an implausible `sync_distance` (Silver's u64 underflow) reads as an unknown distance. `--watch/-w [--interval 5s]`: keeps forwards open (`forwardpool.go`), redraws on a TTY with rates/ETA (`rates.go`), NDJSON per tick under `-o json`. `network stop|start <network>/<id>` (ethereum; `--all`): scale workloads to 0 / back, keep data, deregister / re-register the local eRPC upstream, persist `stopped: true` in values.yaml (sync renders replicas 0; `ResumeInstalled` skips stopped nodes); stop also stamps `stoppedAt` on the running→stopped transition, start clears it, and `network status` shows `stopped (since …, Nd ago, ~N slots behind; data kept)` / JSON `stopped_for{since,seconds,behind_slots_estimate}`, or `time unknown` for older installs (`internal/network/stopped.go`). **Sync guard** (`internal/network/syncguard.go`, runs BEFORE `refreshDeploymentFiles` overwrites the old helmfile, which is the only source of the old pins): compares live StatefulSet container images (container name == client) with the old pin, the new pin and `overrides.yaml`; an image matching none is reported as a hand override that sync reverts. Silver live `< alpha.18` → target `>= alpha.18` (data-format change) prints the manual resync steps (stop → `sync --yes` → delete `<DataDir>/ethereum-<id>/consensus-silver-<net>/*` → start) and needs a TTY confirm (default No) or `network sync --yes`; never deletes data. `pinnedImageTags` reads tags from the template text (client branch → `tag:`); `TestPinnedImageTags_EveryClient` fails on drift. **`overrides.yaml`** in the deployment dir is the durable user values layer: kept by `refreshDeploymentFiles` (`deploymentStateFiles`), and when present Sync passes `--state-values-set hasOverrides=true` so the template appends it as the LAST values entry of the `ethereum` release (e.g. `silver: {image: {tag: …}}`). `network expose <network>/<id> [--beacon] [--execution] [--bind 127.0.0.1] [--beacon-port 5052] [--execution-port 8545] [--allow-public]` (`internal/network/expose.go`): foreground TCP listener on the bind address that pipes each connection to a pooled loopback `kubectl port-forward svc/…` (`forwardPool`); an HTTP API check every 15s drops dead forwards so the next connection reconnects; never forwards the engine API (8551); `--bind` must be an IP literal, loopback or private (RFC1918/ULA) unless `--allow-public` (0.0.0.0, public, CGNAT, link-local; loud warning); refuses stopped/non-ethereum deployments. Upgrade gotcha: a StatefulSet never rolls a pod that never became Ready, so after an ethereum helmfile sync `Sync` calls `rollout.Unstick` (`internal/rollout`): it waits for the controller to observe the new spec (`observedGeneration`), then up to 60s for the normal rollout, then deletes pods whose `controller-revision-hash` != `status.updateRevision` AND that are not Ready (never Ready pods, terminating pods or 0-replica sets), with a notice; PVCs are kept. `obol doctor` check `eth-restarts` (`internal/doctor/ethnodes.go`) warns on an `ethereum-*` container with ≥3 restarts, the last within 24h, printing pod/container/last exit reason and `obol kubectl -n … logs --previous … -c …`. EL/CL pods carry CPU requests (no CPU limits) and memory requests AND limits per network/client/mode from `internal/network/sizing.go` (passed to helmfile by `Sync` as `--state-values-set elMemoryRequestMi=…` etc.; the template also tells each client its limit: GOMEMLIMIT, JVM MaxRAMPercentage, Node max-old-space-size, reth cross-block cache). `--execution-memory`/`--consensus-memory` or `executionMemory`/`consensusMemory` in values.yaml set the LIMIT (request = table value capped at it). `Sync` warns when it will restart clients only to resize them (`warnClientRestarts`) and when the cluster's memory requests would exceed the node's allocatable (`warnMemoryFit`, also at install).
- `sell info` is the buyer's-eye read of the storefront: `obol sell info` prints branding + every on-sale service (rendered from the published `/api/services.json` envelope, i.e. only operationally-ready offers); `obol sell info <name>` focuses one service + how-to-buy; global `--verbose` adds health/detail. Operator health/conditions (incl. not-ready/draining offers) stay under `sell status`. Branding writes live under `sell info set` (no flags on a TTY → interactive; with flags → patch only those fields) and `sell info reset` (no flags → all defaults; with field flags → reset only those). Writes `x402/obol-storefront-profile`; controller merges into the catalog envelope AND the verifier watches the same CM (own informer + RBAC) to brand its 402/SIWX/error pages. Identity fields: `--display-name --tagline --logo-url/--logo-file --contact-email --theme [light|dark|obol] --accent '#hex' --favicon-url/-file --og-image-url/-file --description '<markdown>' --css-file custom.css`. Single-line branding text (display name, tagline, `--register-name`) rejects control chars and `<`/`>` (`storefront.ValidateBrandingText`; controller/verifier drop invalid stored values), and the storefront JSON-LD goes through `safeJsonForScript`. Theme tokens come from one preset map (`internal/storefront/theme.go`, light is default); descriptions render through the single markdown sanitizer (`internal/storefront/richtext.go` — goldmark raw-HTML-off + bluemonday; the ONLY markdown→HTML path, never add another); custom CSS is 64KiB-capped, breakout-checked at set AND render (`SafeCustomCSS`), and targets the stable `data-obol` attributes (contract pinned by `TestPaymentRequiredHTML_LayoutContract`). Per-origin override for hostname-bound offers: `obol sell info set --hostname audit.acme.io --display-name AuditCo …` patches `spec.branding` (field-wise merge over the profile; `--contact-email` stays storefront-wide). Example: `obol sell info set --display-name "Acme Labs" --tagline "Paid APIs." --theme obol --logo-file ./logo.png`. **Dev note**: branding changes need both a dev-built `obol` CLI (`go build -o .workspace/bin/obol ./cmd/obol`) and a current `serviceoffer-controller` image — if `sell info set` times out with `timed out waiting for controller to publish /api/services.json`, the profile ConfigMap was likely applied but the running controller is still publishing the legacy bare-array catalog. Rebuild + roll the controller before retrying: `OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES=serviceoffer-controller OBOL_DEVELOPMENT=true obol stack up`, or `docker build -f Dockerfile.serviceoffer-controller -t ghcr.io/obolnetwork/serviceoffer-controller:latest . && k3d image import … -c <cluster> && kubectl rollout restart deploy/serviceoffer-controller -n x402`.
- `sell mcp [name]` runs a foreground x402-paid MCP server: forwards buyer JSON args to a backend HTTP service, injecting the seller's own API key (buyer never sees it). Payment rides MCP `_meta` (`internal/x402mcp`).
- `sell resume` runs the same `replay.ReplayRecorded` list as `obol stack up` (ends with every persisted sell offer: http/agent/demo-agent via the manifest ledger at `$OBOL_CONFIG_DIR/sell-http/`; `sell inference` is never resumed — legacy cluster-routed descriptors get a warning with the LiteLLM recipe) — run after a host reboot. `--install-boot-unit` adds a systemd user unit (Linux). `sell mcp` is foreground-only, no offer, not resumed.
- `tunnel setup [<token>]`: the one permanent-URL command. Connector-token based (dashboard-managed) — no host binary, no account-wide API key. Accepts the bare connector token, the `--token` flag, a positional arg, or the whole `cloudflared tunnel run --token …` line (prefix stripped via `extractConnectorToken`). Reuses the remote runtime (`ProvisionWithToken` → `TUNNEL_TOKEN` secret, chart `management_mode=remote`); DNS/ingress are configured by the user in the Cloudflare dashboard (route Public Hostname → `http://traefik.traefik.svc.cluster.local:80`), not via API. The API-token provisioning path was removed (no more `tunnel provision`, no setup `--api-token/--account-id/--zone-id/--register-domain`). `tunnel status` reads connector health from cloudflared's in-cluster `/ready`+`/metrics` (port 2000, no token) plus a public HTTP probe (a failed probe makes the status `degraded`, never `active`); concise by default, `--verbose` for replicas/pods, `--no-probe` to stay offline. Buying/transferring a domain happens in the Cloudflare dashboard.
- **Passthrough** (`internal/passthrough`, `cmd/obol/passthrough.go`): `obol kubectl|helm|helmfile|k9s` pass argv verbatim (exactly one leading `--` stripped). Env policy: the `obol` prefix means "target the stack": `KUBECONFIG=<config>/kubeconfig.yaml` always replaces an ambient `KUBECONFIG` (silently) unless the args contain an explicit `--kubeconfig[=]` (`--context` alone doesn't opt out); helmfile also defaults `HELMFILE_FILE_PATH` unless set or `-f/--file` given, and gets `--helm-binary <obol-resolved helm>` prepended unless `-b/--helm-binary` or `HELMFILE_HELM_BINARY` is given; the stack path is set even when missing (never fall back to `~/.kube/config`). `agentruntime.ExecInPod` (hermes) is always pinned to the stack kubeconfig, no override. Plain tools target the stack via `obol env`. No existence gate: stack kubeconfig present (or `--kubeconfig` given) → `passthrough.Exec` (unix `syscall.Exec`: native TTY/signals/exit codes); stack kubeconfig missing → child process + "is the stack up?" hint on non-zero exit. Child path (`passthrough.Run`, also Windows) forwards SIGTERM/SIGHUP, maps signal deaths to 128+n, and returns `*passthrough.ExitError` (urfave ExitCoder) so defers run before obol exits. Tool resolution via `passthrough.ResolveTool`: same order as `cfg.ToolPath`, plus a warn-and-use fallback for a version-incompatible `$PATH` copy (stack up stays strict). obol global flags before a passthrough (`obol -o json kubectl …`) are an error (root Before). `<TAB>` after `obol kubectl …` runs the tool's cobra `__complete`. Golden tests use the test binary as a stub tool (`internal/passthrough/stubtool`, `OBOL_KUBECTL`/`OBOL_HELM`).
- `hermes` is passthrough to native hermes CLI via `hermes.CLI()` (cmd/obol/hermes.go) → `agentruntime.ExecInPod` (exec'd `kubectl exec -i[-t]`, `-t` only when stdin+stdout are TTYs). `--agent <id>`/`--agent=<id>` is recognised only as the first argument (else `OBOL_AGENT`); one `--` right after it is consumed; everything else reaches Hermes verbatim. No Go-level subcommands registered; a leading `-h/--help` prints obol's help without a cluster.
- `bootstrap` (cmd/obol/bootstrap.go) is a hidden command for installer use only — not user-facing.
- `doctor` (`internal/doctor`, `cmd/obol/doctor.go`): read-only checks, each a `doctor.Check` (`NeedsCluster` ones skip when the cluster probe fails; `Online` ones skip with `--offline`), run concurrently with a per-check timeout and printed grouped via `ui.Check`. Every warn/fail carries the exact fix command. `--fix` runs only a check's `Repair` for results it marked `fixable` (missing pinned tools, stale kubeconfig, empty x402 CA bundle). Exit 1 on any fail (`--strict`: warnings too). The Ollama check (Linux) is OK when Ollama listens on the Docker bridge gateway (same lookup as obolup: `docker network inspect bridge` → docker0 → 172.17.0.1), warns on all interfaces (no auth) or loopback-only (k3d can't reach it; skipped on k3s); on the bridge with no `OLLAMA_HOST` in the env it stays OK and adds `Result.Hint` (the export line; hints print under ok/info results, `Fix` only under warn/fail). New checks: add to `doctor.Checks`, keep them read-only, and test with the fake `Env` in `doctor_test.go`. Wallet checks read only a keystore's `address` field.
- **Host tools** (`internal/tools`): kubectl/helm/k3d/helmfile/k9s + helm-diff are pinned with per-platform sha256 in `internal/tools/manifest.yaml` (versions must equal obolup.sh pins — `TestManifestMatchesObolup`). NEVER `filepath.Join(cfg.BinDir, "<tool>")`; use `cfg.ToolPath("<tool>")` (order: `OBOL_<TOOL>` env → `cfg.BinDir` → compatible `$PATH`). `obol stack init/up` auto-install missing required tools; `obol upgrade` installs/upgrades obol-managed copies only (never PATH/env ones). helm-diff goes into `helm env HELM_PLUGINS`. Helm 4: every `helm upgrade`/`helmfile sync` must carry `helmcmd.UpgradeFlagsForVersion`/`SyncFlagsForVersion` (`--server-side=true --force-conflicts` on helm ≥4, nothing on 3) so Helm-3-installed releases converge on SSA and helm takes ownership over obol's own `kubectl apply` writes.
- **Ollama** (`obolup.sh` `install_ollama*`, only with consent: prompt or `OBOL_INSTALL_OLLAMA=true`; `--yes` is not enough): NOT in manifest.yaml and NEVER Ollama's install.sh. Pinned `OLLAMA_VERSION` + `OLLAMA_SHA256_{LINUX_AMD64,LINUX_ARM64,LINUX_AMD64_ROCM,DARWIN}` + `OLLAMA_SHA256_VERSION` (Renovate bumps only the version; `TestObolupOllamaPins` fails until the shas from the release's `sha256sum.txt` and `OLLAMA_SHA256_VERSION` are updated). Linux: GitHub `ollama-linux-<arch>.tar.zst` (needs zstd), verified before extraction, extracted to `/usr/local/lib/ollama.obolup-new`, swapped in (old kept until the new binary is in place; stamp `lib/ollama/.obolup-install`); ROCm bundle only if `/dev/kfd`; GPU only reported, never drivers/apt/modules (driver-leftover hint is read-only). Unit `/etc/systemd/system/ollama.service` written only if missing or carrying the `# Managed by obolup.sh` marker (Ollama's own unit replaced on consent, backup `.obolup-backup`; any other unit gets only the `ollama.service.d/obol-host.conf` bind drop-in), sandboxed (NoNewPrivileges, ProtectSystem=strict + ReadWritePaths=ollama home, ProtectHome, PrivateTmp; no device restrictions), `After=docker.service` without Requires/Wants (+ `StartLimitIntervalSec=0` retries until docker0 exists), restart only on change. Bind `OLLAMA_HOST=<docker bridge gateway>:11434` (k3s / rootless Docker: Ollama default 127.0.0.1 + warning); the legacy 0.0.0.0 `obol-host.conf` is removed. `obol` finds the docker0 bind without `OLLAMA_HOST` (`model.ollamaEndpoint`); the CLI needs the `export OLLAMA_HOST=…` line obolup offers for the shell profile; when not added (no TTY, declined, profile sets another value) `print_ollama_env_reminder` repeats it with the reason at the end of the run (once; also before `print_instructions`' failure returns, since `set -e` ends main there). Helpers used in `$(…)` (`ollama_stamp_field`, `ollama_free_mb`) end with `|| true`: obolup runs under `set -euo pipefail`, and `install_ollama` must survive a bare call (`TestObolupOllamaBareCallMissingStamp`). macOS: verified `Ollama-darwin.zip` → `/Applications/Ollama.app` swap, app defaults (Docker Desktop reaches 127.0.0.1 via host.docker.internal). Tests: `internal/tools/obolup_ollama_test.go` source the script with `OBOLUP_SOURCE_ONLY=1`.

## Infrastructure Stack

Deployed by `obol stack up` from `internal/embed/infrastructure/`. Key templates (`base/templates/`): `llm.yaml` (LiteLLM + Ollama), `x402.yaml` (x402-verifier + serviceoffer-controller), `obol-agent.yaml` (singleton ns), `serviceoffer-crd.yaml`, `registrationrequest-crd.yaml`, `obol-agent-monetize-rbac.yaml`, `local-path.yaml`. Plus `cloudflared/` Helm chart, `values/*.yaml.gotmpl` (eRPC, monitoring, frontend).

**Memory**: every stack container sets a memory request AND limit (no CPU limits added), so no pod grows until the node runs out: base templates (`embed_memory_limits_test.go`), chart values in `values/` + `helmfile.yaml`, the default Hermes agent (`hermes.TestGenerateValues_MemoryLimits`) and controller-rendered pods (`serviceoffercontroller/resources.go`, `TestRenderedPodsHaveMemoryLimits`). New containers need both.

Namespaces: eRPC -> `erpc`, Frontend -> `obol-frontend`, Cloudflared -> `traefik`, Monitoring/Prometheus -> `monitoring`, LiteLLM -> `llm`, x402-verifier + serviceoffer-controller -> `x402`, default obol-agent (Hermes) -> `hermes-obol-agent`. ServiceOffer + RegistrationRequest CRDs (cluster-scoped).

## Monetize Subsystem

Payment-gated access to cluster services via x402 (HTTP 402 micropayments, Traefik ForwardAuth). Supports USDC (EIP-3009) and OBOL (Permit2) via `--token [USDC|OBOL]`; default USDC on Base Mainnet. Token registry: `internal/x402/tokens.go`.

**Sell flow**: `obol sell http` -> ServiceOffer CR -> controller reconciles: ModelReady -> UpstreamHealthy -> PaymentGateReady (x402 Middleware) -> RoutePublished (HTTPRoute) -> Registered (RegistrationRequest + optional ERC-8004) -> Ready. Traefik routes `/services/<name>/*` through ForwardAuth to upstream.

**Buy flow**: `buy.py probe` sees 402 pricing -> `buy.py buy` validates on-chain token contract -> pre-signs payment auths (ERC-3009 for USDC, Permit2 for OBOL) into `PurchaseRequest` CR in agent ns -> serviceoffer-controller writes buyer config/auth into `llm` ns, publishes `paid/<remote-model>` -> the `x402-buyer` Deployment spends one auth per paid request. Agent-managed refill: `buy.py process --all`, NOT the controller.

**buy.py** at `${OBOL_SKILLS_DIR:-/data/.hermes/obol-skills}/buy-x402/scripts/buy.py` (skill: `buy-x402`, not `buy`):
```
probe  <endpoint-url> [--model <id>]                 Probe x402 pricing (--type http|inference|agent)
pay    <url> [--data <json>] [--max-price <n>]       One-shot paid request (1 auth, X-PAYMENT; no sidecar; --data implies POST)
pay-agent <url> --message '<text>' [--max-price <n>] One-shot paid STREAMING agent call: POSTs
       [--data <json>] [--timeout <s>]               /v1/chat/completions stream:true, SSE → stdout (1h default timeout)
buy    <name> --endpoint <url> --model <id>          Pre-sign auths + create PurchaseRequest
       [--budget <micro-units>] [--count <N>]
       [--auto-refill] [--refill-threshold <N>] [--refill-count <N>]
process <name> | --all                                Reconcile auto-refill against live sidecar state
list                                                  List purchased providers
status <name>                                         Sidecar auth pool + spent count
balance [--chain <network>]                           Wallet address + USDC balance
maintain                                              Alias for process --all
```
One-shot `pay`/`pay-agent`/`go` refuse quotes above `--max-price` (token units; default env `OBOL_BUY_MAX_PRICE` else 1) before signing; generated buy prompts add `--max-price` when an offer costs more. `obol buy` only follows catalog endpoints on the seller's origin or a public https DNS name (no IPs, localhost, .local/.internal/.svc/cluster.local, obol.stack). `buy.py balance` prints `Wallet: 0x...` as first line. No `wallet` subcommand.

**Endpoint URL: host vs pod**: `obol.stack:8080` resolves only on Mac host (DNS resolver). From any pod always use Traefik cluster-internal address:
- Host:   `http://obol.stack:8080/services/<name>/...`
- In-pod: `http://traefik.traefik.svc.cluster.local/services/<name>/...`

**Direct HTTP buy (no LiteLLM / no x402-buyer)**: NOT a supported production path through Traefik ForwardAuth. Keep `verifyOnly: true` on `x402-verifier` — verifies payment, skips settlement. Use standalone `obol sell inference` (no stack, or `--standalone`) for raw `X-PAYMENT` buyers (gateway settles in-process after upstream success).

Port-forward to `x402-verifier` and calling `/verify` directly: MUST set `X-Forwarded-Uri` (and usually `X-Forwarded-Host`) as Traefik does; otherwise **403** `forbidden: missing forwarded URI`. Verifier endpoint is ForwardAuth integration/debugging only, not a full paid-request path.
`sell http --upstream ollama`: requests with `Host: obol.stack` may be rejected upstream with **403**. Prefer `x402-buyer` for paid production; prefer standalone `obol sell inference` for raw `X-PAYMENT`.

**Standalone inference gateway** (`obol sell inference`): standalone only — a host with a stack kubeconfig is refused with the LiteLLM recipe (`obol model setup custom --endpoint <host>/v1 --model <id>` + `obol sell http <name> --upstream litellm --port 4000 --namespace llm --model <id> --per-mtok …`) unless `--standalone`. The gateway always runs its own x402 middleware and serves only `inference.PaidRoutes` (`POST /v1/chat/completions|completions|embeddings`, `GET /v1/models`, all paid) + `GET /health`; everything else 404s before the upstream.

**Quick full-cycle smoke test** (sell + buy):
1. POST seller route without `X-PAYMENT`, expect `402` + accepts requirements
2. `buy.py buy <name> --endpoint <url> --model <id> --count N`, expect PurchaseRequest `Ready` + sidecar `/status` `remaining > 0`
3. Send LiteLLM request with model `paid/<remote-model>`, expect `200`
4. Sidecar `/status` moves `remaining -1`, `spent +1` after one paid call
5. Create purchase with `--auto-refill ...`, run `buy.py process --all`, confirm loop only signs when live `/status` at or below threshold

**PurchaseRequest status caveat**: `PurchaseRequest.status` (`conditions[].message`, `remaining`, `spent`) is controller's last reconciled snapshot, NOT live per-request counter. For real-time auth pool + refill decisions, always query `x402-buyer` `GET /status` in litellm pod.

**CLI**: `obol sell pricing --pay-to --chain`, `obol sell inference <name> --model --pay-to --price|--per-mtok [--token USDC|OBOL] [--standalone]`, `obol sell http <name> --pay-to --chain --price|--per-request|--per-mtok --upstream --port --namespace --health-path [--model (litellm only)] [--token USDC|OBOL]`, `obol sell update <name> -n <ns> [price/pay-to/--accept] [--model]`, `obol sell list|status|stop|delete`, `obol sell register --chain [--name]`, `obol sell register x402scan [--origin]`.

**x402scan registration** (`obol sell register x402scan`, `internal/x402scan/`): submits the storefront origin to the x402scan.com discovery index via `POST /api/x402/registry/register-origin`. Auth is SIWX (EIP-4361/SIWE challenge in the 402 body, signed EIP-191 by the agent's remote-signer via `POST /api/v1/sign/{addr}/message`, retried with the payload base64-encoded in the `SIGN-IN-WITH-X` header). x402scan crawls the origin's `/openapi.json` (already published with `x-payment-info` per paid op) and live-probes each endpoint for a real 402. Rejects `obol.stack`/localhost and `*.trycloudflare.com` quick-tunnels locally — needs a permanent tunnel hostname. Idempotent; stale offers are deprecated server-side.

**`obol sell http` flag reference** (common mistakes: `--wallet` is a deprecated alias for `--pay-to`; `--network` is an alias for `--chain`):
```
--pay-to      0x...          USDC recipient address (primary; --wallet deprecated alias)
--chain       base-sepolia   Payment chain
--token       USDC           Payment token (USDC, OBOL)            [default: USDC]
--per-request 0.001          Price per request     (or --price, --per-mtok, --per-hour)
--upstream    ollama         Upstream k8s service name
--model       qwen3.5:9b     LiteLLM model_name (REQUIRED with --upstream litellm, rejected
                             otherwise; validated against the LiteLLM model list). Stored as
                             spec.model{name,runtime: litellm}; the gateway overwrites the
                             buyer's `model` with it. Change: `obol sell update <n> -n <ns> --model X`.
--port        11434          Upstream service port                 [default: 8080]
--namespace   llm            Controls TWO things with the same value [default: "default"]:
                               1. ServiceOffer CR namespace
                               2. upstream k8s service namespace
--health-path /api/tags      Upstream health check path            [default: /health]
--hostname    audit.acme.io  Dedicated public origin: offer routes rooted at "/" on that
                             hostname (rewritten into /services/<name> before the gate),
                             plus per-offer /openapi.json + /.well-known/x402 + landing page.
                             One offer per origin (HostnameConflict). Storefront catch-all
                             skips offer-bound hostnames. Bind later via
                             `obol tunnel hostname add <host> --offer <ns>/<name>`.
--async                      Broker-mediated delivery: paid call settles at acceptance → 202
                             {jobId, statusUrl, jobToken}; broker (job-broker deploy, x402 ns,
                             SQLite on PVC) replays upstream with no deadline. Free /jobs/<id>
                             status (dual HTML/JSON); result gated to paying wallet (SIWX) or
                             jobToken (--result-visibility public → id is the capability).
                             --job-ttl (default 72h) → 410 after. No refunds (settle-at-accept).
--max-in-flight/--rps        Traefik inFlightReq/rateLimit middleware on the offer routes.
--route       path=/x,...    Repeatable route-table entry: path=/submit[,methods=POST|GET]
                             [,gate=paid|free|auth][,price=0.5][,summary=...]. Declaring ANY
                             route makes the table exhaustive (undeclared paths 404) — add
                             path=/*,gate=paid for a catch-all. gate=free skips payment;
                             gate=auth requires SIWX wallet sign-in (EIP-4361; verifier serves
                             <offer>/auth + /auth/verify; upstream gets X-Verified-Wallet,
                             paid routes get X-Payment-Payer — client-supplied copies are
                             stripped). Reserved paths (/api, /openapi.json, /skill.md, /rpc,
                             /.well-known, bare /services, /) are rejected.
                             Full guide: docs/guides/route-gating-and-auth.md
```
**Critical**: `--namespace` sets BOTH the ServiceOffer namespace and the upstream service namespace to the same value. Always pass the same `-n <namespace>` to every follow-up command (`sell status`, `sell stop`, `sell delete`). The CLI itself prints the correct namespace after creation.

Example — expose Ollama (lives in `llm` ns) as a paid endpoint:
```bash
obol sell http ollama-gated \
  --upstream ollama --port 11434 --namespace llm --health-path /api/tags \
  --per-request "0.001" --chain "base-sepolia" --pay-to "0x<wallet>"
# CLI prints: "Check status: obol sell status ollama-gated -n llm"

obol sell status ollama-gated -n llm
obol sell stop   ollama-gated -n llm
obol sell delete ollama-gated -n llm --force   # --force when there's no TTY to confirm
```

**ServiceOffer CRD** (`obol.org`): Source of truth for monetized service intent. Spec fields — `type` (inference|fine-tuning|http|agent), `model{name,runtime}`, `upstream{service,namespace,port,healthPath}`, `payment{scheme,network,payTo,asset,price{perRequest,perMTok,perHour,perEpoch},maxTimeoutSeconds}`, `path`, `hostname`, `branding{displayName,tagline,logoUrl,theme,accentColor,faviconUrl,ogImageUrl,description,customCss}` (per-origin identity override for hostname-bound offers; field-wise merge over the storefront profile), `registration{enabled,name,description,image,services,skills,domains,supportedTrust,metadata}`, `provenance`, `drainAt`, `drainGracePeriod`. Type `agent` resolves upstream from an Agent CR via `agent.ref`. Declared in `internal/monetizeapi/types.go`. `payments[]` is capped at 16 and `routes[]` at 128 (`monetizeapi.MaxServiceOffer*`, also enforced by the CLI): every list/map/string under a CEL rule must be bounded or the apiserver rejects the CRD for exceeding its CEL cost budget (`internal/embed/embed_crd_celcost_test.go`; CI's `crd-apply` job server-side applies every embedded CRD to a k3s apiserver from `k3d-config.yaml`).

**x402-verifier** (`x402` ns): ForwardAuth middleware only. No match -> pass through. Match + no payment -> 402. Match + payment -> verify with facilitator. `verifyOnly: true` permanent (set in `internal/embed/infrastructure/base/templates/x402.yaml:35`). `x402-verifier` is NOT the final settlement point for the supported production flow; it gates requests before they reach settlement-aware components (`x402-buyer`). Static defaults from `x402-pricing` ConfigMap; live per-offer routes derived in-memory from published ServiceOffers. Offers whose upstream is `litellm` get the LiteLLM master key injected, so their rules carry `UpstreamPaths` (`internal/x402/upstream_paths.go`): only chat/completions/embeddings reach LiteLLM; every other path (e.g. `/model/new`, `/key/generate`) 404s before any 402, as do percent-encoded or dot-segment paths. They also carry `BodyPolicy: litellm` (`internal/x402/body_policy.go`, applied in `HandleProxy` before payment): the seller, not the buyer, picks the model — the JSON `model` is overwritten with `spec.model.name`, body fields outside a per-path OpenAI allowlist are dropped (LiteLLM merges request kwargs over deployment params, so `fallbacks`/`extra_body`/`custom_llm_provider`/`metadata` would re-select a model), the query string (`?model=` beats the body in LiteLLM) and `x-litellm-*` headers are stripped. `n`/`best_of` are dropped on LiteLLM and agent offers (one completion per flat-priced request). `max_tokens`/`max_completion_tokens` pass through unbounded — a seller pricing consideration: a per-request price must cover the longest completion the pinned model will produce (or price per-MTok). Non-POST → 405, non-JSON/compressed → 400, >16MiB → 413, offer without a model → 503 (controller also holds it at `ModelReady=False MissingModel`); all before the 402. `HandleVerify` (ForwardAuth) refuses body-policy rules outright since it can't rewrite bodies. **One payment, one request**: `PaymentInUseRegistry` (`internal/x402/payment_inuse.go`, shared by HandleProxy/HandleVerify; the standalone gateway has its own) claims (scheme, network, [asset,] payer, nonce) after verify and before the upstream — a duplicate gets 409 `payment_in_use`; released at once if the request didn't settle, held until validBefore/deadline (≤10 min) if it did (verify-only always counts as settled). It is per-process, which is why the verifier stays `replicas: 1`. **Prices** parse exactly (`internal/schemas/amount.go`, big.Rat, no floats): plain decimals only, ≤ token decimals (USDC 6, OBOL 18), > 0, ≤ 1e12; per-MTok rounds UP to ≥1 atomic unit. The CRDs enforce the same grammar on every price field (pattern + non-zero CEL). The pinned model is advertised as `accepts[].extra.model` + the bazaar chat example. Discovery (`openapi.json`, `/.well-known/x402`, skill.md try-it, call hint) advertises `POST <root>/v1/chat/completions` (+ `/v1/completions`, `/v1/embeddings` in OpenAPI) for these offers, never `GET <root>` (`isLiteLLMHTTPOffer`, route-table offers excluded), and the controller never republishes LiteLLM's own OpenAPI (it lists the admin API).

**Agent-backed offers** (`obol sell agent <name>`): wrap an `Agent` CR (from `obol agent new`) in a `type=agent` ServiceOffer. Controller resolves `spec.agent.ref` -> agent's Hermes endpoint (port 8642), surfaces `agentModel`/`agentSkills`/`agentRuntime` in the 402 `extra`, gates `/services/<name>/*` via `x402-verifier.HandleProxy`. Hermes serves OpenAI-compatible `/v1/chat/completions` (streaming + non-streaming, same path). The verifier injects the agent's `API_SERVER_KEY`, which Hermes treats as operator access to its whole API server (`/api/sessions*` = every buyer's transcripts, `/api/jobs*` = scheduled runs, `/v1/runs*`, `/v1/responses` + stored `GET/DELETE /v1/responses/{id}` and shared `conversation` names, `/v1/artifacts*`, `/v1/browser-control/*`, `/p/{profile}/*` mirrors, ...), so agent rules carry `UpstreamPaths: ["POST /v1/chat/completions"]` (entries are `"METHOD /path"` or bare `/path`; bare-base / `/chat/completions` POSTs normalize first) and `BodyPolicy: agent`: the buyer's `model`/`provider`/`model_options` (Hermes honors an explicit `provider` regardless of `direct_model_requests`), the query string and every `X-Hermes-*` header (`X-Hermes-Session-Id` loads another session's history, `-Session-Key` another memory scope) are stripped before payment. Session isolation: without `X-Hermes-Session-Id`, Hermes derives the session (task sandbox, background processes, memory scope) as `sha256(system prompt + first user message)`, so the gateway prepends a system message with a random 128-bit request id to every agent chat body (`isolateAgentSession`; final order: payer note, request id, buyer messages) — each paid request gets a fresh, unguessable session, while multi-turn history still rides in the body. Do NOT switch to injecting a random `X-Hermes-Session-Id`: Hermes then loads history from its DB for that id and drops the in-body history. `Idempotency-Key` is stripped too (Hermes scopes its replay cache by the shared API key). An unpaid GET/HEAD of a path-restricted offer's root still renders the 402 paywall (catalog `endpoint` links there) but is never proxied (`paywallPreview`). Update `hermesBuyerPaths` (`internal/x402/upstream_paths.go`) if a new buyer-facing Hermes endpoint is ever advertised.

**Streaming**: SSE chunks flush per-write end-to-end through `x402-verifier.HandleProxy` (seller gateway for `sell agent`/`sell http`). Prefer `stream: true` for any paid agent inference that may exceed Cloudflare quick-tunnel's ~100s idle window — non-streaming sends zero bytes until upstream is done, so the tunnel drops before the buffered body arrives. `statusRecorder.Flush` (`internal/x402/verifier.go`) MUST forward to the underlying `http.Flusher`; embedding the bare `http.ResponseWriter` hides the concrete Flusher and silently buffers the whole response. `HandleProxy` must also keep `EnableFullDuplex()` — otherwise net/http drops the unread request body at the first SSE flush and the upstream stream is cut (`unexpected EOF`). Regression: `internal/x402/verifier_test.go::TestVerifier_HandleProxy_StreamsSSEChunks`.

**serviceoffer-controller** (`internal/serviceoffercontroller/`, binary `cmd/serviceoffer-controller/`): Watches ServiceOffers + RegistrationRequests, adds finalizers, creates Middleware + HTTPRoute, publishes registration resources, drives tombstone cleanup on delete.

**ERC-8004**: Registration publication isolated behind `RegistrationRequest`. Controller serves `/.well-known/agent-registration.json` from dedicated child resources, watches the chain selected by the offer's `payment.network` (`mainnet`, `base`, `base-sepolia`) for the matching registration tx — submitted by the operator via `obol sell register`, never by the controller. Per-chain RPC routed through in-cluster eRPC at `http://erpc.erpc.svc.cluster.local/rpc/<alias>` (override via `ERC8004_RPC_BASE` env on controller; default `http://erpc.erpc.svc.cluster.local/rpc` in `internal/erc8004/abi.go:27`). `obol sell register --chain` defaults to `mainnet` (cmd/obol/sell.go:2752); `obol sell http --chain` defaults to `base` (cmd/obol/sell.go:538).

**RBAC** (`internal/embed/infrastructure/base/templates/obol-agent-monetize-rbac.yaml`): Controller owns child-resource + registration write access. Agent (Hermes SA in `hermes-obol-agent`; the `openclaw-monetize-*` role names are historical) gets read on `serviceoffers` + `serviceoffers/status`, full CRUD on `serviceoffers` + `purchaserequests` for compatibility commands, and agent-factory writes on `namespaces`, `secrets`, `agents` (hermes-only). Cluster-wide **read** (`openclaw-monetize-read`): pods, pods/log, services, endpoints, namespaces, nodes, PVCs, events (core + `events.k8s.io`), deployments/statefulsets/replicasets/daemonsets, jobs/cronjobs — so Hermes can steward `ethereum-<id>` nodes and DV pods. Never cluster-wide: `secrets` and `configmaps` (litellm-config custom-endpoint `api_key`, `hermes-config` LiteLLM master key, `erpc-config` basic-auth/paid RPC URLs, `x402-buyer-auths` pre-signed vouchers, dv-pod `prometheus` remote-write token). ConfigMap read is per namespace: network `templates/agent-rbac.yaml` binds `obol-agent-network-role` to `hermes-obol-agent/hermes`; DV pods need a resourceNames-scoped Role from the dv-pod chart. Guarded by `TestHermesReadRBAC_ClusterVisibility` + `TestNetworkAgentRBAC_BindsHermes`.

## RPC Gateway

`obol network add|remove` manage remote RPCs via eRPC ConfigMap (`network status` shows each chain's upstreams and which one is serving). Default: read-only (blocks `eth_sendRawTransaction`, `eth_sendTransaction`). `--allow-writes` flips readOnly → route `eth_sendRawTransaction` to the user-chosen upstream via eRPC per-method selection policy. `--endpoint` adds a custom RPC directly (skips ChainList). Key functions in `internal/network/rpc.go`: `AddPublicRPCs()` (ChainList), `AddCustomRPC()`, `ListRPCNetworks()`. Record-on-write: add/remove update `$CONFIG_DIR/rpc/recorded-upstreams.yaml` (`internal/network/record.go`); `obol stack up` replays via `ReconcileRecordedRPCs()` so remote RPCs survive cluster recreation. Local-node upstreams are NOT recorded (`network sync` re-registers them). **Durable eRPC operator config** (so local baskets are not lost on stack up): `obol network erpc set|status|reset` persists `$CONFIG_DIR/rpc/erpc-overlay.yaml` (merge-by-id into the live ConfigMap; not a full replace) and re-applies after recorded remotes on stack up via `ReconcileERPCOverlay()` (`internal/network/overlay.go`, #763). Example: `examples/erpc-overlay-hyperevm.yaml`. eRPC 0.5 answers `eth_chainId`, `net_version`, `net_listening`, `net_peerCount`, `web3_clientVersion` and `eth_syncing` itself (per-network `evm.localAnswers` turns one off) and `eth_blockNumber` from its served tip without dispatching, so node health checks must hit the node Service, not `/rpc`; the `network status` probe sends `X-Erpc-Enforce-Highest-Block: false` so its `eth_blockNumber` is forwarded and names the serving upstream.

## Network Management

Two-stage templating: `values.yaml.gotmpl` annotated with `@enum`/`@default`/`@description` → CLI flags (dynamic `--id`, `--mode`, `--since`, etc. generated by `internal/network/parser.go`) → rendered `values.yaml` (Stage 1), then `helmfile sync --state-values-file values.yaml --state-values-set id=<id>` (Stage 2). Unique namespaces: `<network>-<id>` where ID is petname or `--id <name>`. Local Ethereum nodes are auto-registered as an eRPC upstream via `RegisterERPCUpstream()` (prepended; writes blocked on local → routed to remote). eRPC 0.3+ (0.5 today) ranks upstreams by score, not array order: networks without an explicit `evalFunc` get `sortByScore` + `stickyPrimary` (hysteresis 0.10, 30s), so after a local node restart eRPC can keep answering from a remote upstream for a while even once local is at head. Making local strongly preferred needs an explicit per-network `evalFunc` (planned follow-up, needs a host test).

**Ethereum `--mode full|archive`** (default `full`): reth pruned full node (~500GB exec / ~200GB cons mainnet, ~100GB / ~50GB testnet) vs archive node retaining all historical state (~4.5TB exec / ~500GB cons mainnet, ~300GB / ~100GB testnet). Archive mode for state replay (block explorers, historical `eth_call`, indexers); full mode is the right default. Mode flows through to: (a) reth `--full` arg in `internal/embed/networks/ethereum/helmfile.yaml.gotmpl`, (b) PVC sizing in `templates/pvc.yaml` via `executionStorageSize`/`consensusStorageSize`, (c) helmfile `persistence.size`. `obol network install ethereum` runs disk-space preflight via `internal/network/preflight.go` — warns when `cfg.DataDir` free disk < expected, prompts, auto-continues in non-interactive mode (no TTY / JSON output). Other execution clients (geth, nethermind, besu, erigon) ignore the mode flag.

**Ethereum metrics**: EL/CL subchart ServiceMonitors are enabled with `release: monitoring` so kube-prometheus-stack scrapes them.

**Silver** (alpha CL, gattaca-com, images on `ghcr.io/gattaca-com/silver`, amd64+arm64 since alpha.20): images are distroless from alpha.21 (no `sh`), so the template sets a shell-free `customCommand` (`silver --config=/config/config.toml --jwt-secret=/data/jwt.hex --execution-endpoint=http://ethereum-execution:8551 --network=<net> --beacon-api-bind=0.0.0.0:5052`; customCommand drops the chart's `extraArgs`). The explicit bind is required: the image's `SILVER_BEACON_API_BIND=0.0.0.0:5051` beats `beacon_api_bind` in the chart's config.toml, and only the flag beats the env. One `$beaconPort` (5052) feeds silver `httpPort` (= the `http-api` port the probes use), the bind flag and the metadata ConfigMap; guarded by `TestEthereumHelmfile_SilverCommand`. No `external_ip_v4`: discv5 sets the ENR address from peers' PONG votes. The silver `config` (appended to the chart's config.toml, dotted keys) sets `beacon_api_allowed_hosts` to the deployment's `ethereum-beacon` names (bare, `.ethereum-<id>`, `.svc`, `.svc.cluster.local`) plus `host.docker.internal`: alpha.23 answers 403 "host not allowed" for any other non-IP, non-localhost Host header, which refused every in-cluster dv-pod. Never `*`. It also enables `metrics` on 0.0.0.0:5054 (Silver has no /metrics on the API port): `extraPorts` adds a `metrics` Service port, the chart's ServiceMonitor is off for silver, and the `ethereum-metadata` raw release adds ServiceMonitor `ethereum-beacon-silver` (port `metrics`, `release: monitoring`, job `ethereum-beacon` for the dashboard). Callers by service name: dv-pods, Hermes skills (`ethereum-networks`, `obol-stack` SKILL.md use `ethereum-beacon.ethereum-<id>.svc.cluster.local`), all covered; network status/expose go through 127.0.0.1 forwards. alpha.18 changed the on-disk format (see the sync guard). Renovate tracks it via the docker datasource (packageRule: multi-arch `vX.Y.Z-alpha.N` tags only); `sifrai/grandine` is restricted to plain `X.Y.Z` tags. **Hoodi Gloas/Amsterdam** (epoch 143616 = timestamp 1797361944, 2026-12-15 19:12:24 UTC; scheduled upstream by eth-clients/hoodi#35, merged 2026-11-28): pins that schedule it as of 2026-12-07: reth v2.12.0, Besu 26.11.3, Nethermind 2.3.0, Erigon v3.8.3, geth v1.17.11, Teku 26.11.1, Lodestar v2.0.0 (major: still Node, same entrypoint; it removed deprecated flags (lodestar#10613), none of which the ethpandaops chart passes; prunes history by default), Nimbus v26.11.2, Prysm v7.4.0 (v7.3.3 scheduled the epoch but with pre-spec-update upgrade logic; v7.4.0 is the mandatory Hoodi release), Silver alpha.27 (alpha.23+), plus two release candidates pinned **on Hoodi only** (`{{ if eq .Values.network "hoodi" }}` branches above the renovate-tracked stable pins; delete each branch once the final ships): Lighthouse v8.4.0-rc.1 and Grandine 3.0.0-rc.5. The sync guard's `pinnedImageTags(helmfile, network)` follows those branches (`TestPinnedImageTagsMatchRender`). Lighthouse v8.4.0-rc.0 schedules the withdrawn epoch 132352, so never pin it. Every supported client now has a pin that schedules it. No CI job or test pulls client images (`verify-release-images.sh` checks only ghcr.io/obolnetwork images), so an rc tag pin passes CI as long as the tag exists.

**Ethereum `--since` (partial archive)**: when `--mode=archive` would otherwise mean genesis-to-tip, `--since` bounds the archive at a known historical point → reth `--prune.{account-history,storage-history,receipts,bodies}.{before,distance}` flags. Accepted forms: EL hardfork names (`merge`, `shanghai`, `cancun`, `prague`, `osaka` — mainnet only, verified block numbers in `internal/network/hardforks.go`); durations (`365d`, `1y`, `6mo` — resolved against post-merge 12s slot rate → distance in blocks); raw block numbers (`22500000`); or `genesis`/`all` (full archive, no extra args). Resolution in `resolveEthereumArchiveScope` in `internal/network/picker.go`: `--since` wins outright; `--mode` unset + TTY → full vs archive picker; `--mode=archive` without `--since` + TTY → Archive scope picker (hardfork presets + custom block + 365 days + genesis). Non-TTY: mode unset → `full`; mode=archive → `since=genesis`. Resolved scope written to `values.yaml` as `since` (canonical token: `cancun`, `365d`, a block, or `genesis`) + `pruneKind`/`pruneBlock`/`pruneDistance`, + storage profile `executionStorageSize`/`consensusStorageSize`/`diskRequirementGB`. Partial archive wired only for reth; geth/besu/erigon/nethermind emit warning, run with chart defaults. Hardfork-name presets rejected on testnets (mainnet block numbers don't apply). `network list`/`status` show the scope via `FormatArchiveScope` (`archive since cancun (block 19,426,587)`, `archive, last 365d`; older installs with empty `since` get the hardfork named from `pruneBlock`), JSON `archive_scope` + `since`/`prune_*`.

## Stack Lifecycle

| Command | Action |
|---------|--------|
| `obol stack init` | Generate cluster ID (petname), resolve absolute paths, write k3d.yaml (incl. the node memory cap `serversMemory`: `--node-memory`/`OBOL_NODE_MEMORY`, default Docker's MemTotal minus clamp(25%, 4–8 GiB), `off` disables; `internal/stack/nodememory.go`), copy infrastructure. `--force` that switches backend destroys the old cluster only after a TTY confirm (default No) or `--yes`, even when nothing looks live or the cluster can't be checked |
| `obol stack up` | `k3d cluster create`, cap the server container's memory with swap off (`enforceNodeMemory`: `docker update --memory X --memory-swap X`; adds a missing cap, never changes an existing one), export kubeconfig, k3s auto-applies manifests, auto-configures LiteLLM with Ollama models (preserves Ollama modified-time order; `:cloud` aliases demoted behind local chat models; embedding-only models last; warns + suggests `ollama pull qwen3.5:4b` when empty or all-`:cloud`), re-imposes recorded model config (`model.ReconcileRecorded` — operator's `obol model` choices win over auto-detect), deploys default Hermes agent, applies agent capabilities, starts persistent Cloudflare tunnel, then runs the ONE record replay list `replay.ReplayRecorded` (`internal/replay.Order`, shared with `obol sell resume`; best-effort per step + `n ok / n warned` summary): models → local networks whose helm release is missing/failed → RPC upstreams → eRPC overlay (#763) → x402 pricing (`$CFG/x402/pricing.yaml`) → AgentIdentity (`$CFG/identity/<ns>__<name>.json`, seeds status.registrations) → Hermes instances whose release is missing/failed → Agent CRs → storefront → apps whose helm release is missing/failed (a deployed app is never re-synced on stack up, so a pending values.yaml edit can't restart a live DV; `obol app sync` applies it) → sell offers (`resumeSellOffers`). New replayable state = add a step to `replay.Order`, never inline in `runStackUp`. Guards: `internal/replay/replay_test.go`, `cmd/obol/stackup_resume_guard_test.go` **Defaults tree**: hand-edits to `$CONFIG/defaults` are kept on refresh (`internal/defaults/preserve.go`, sha256 manifest `defaults/.obol-defaults-manifest.json`): when the shipped default changed too, the new one lands in `$CONFIG/defaults.obol-new/<rel>` (never beside the file — helm renders everything in `templates/`) with a warning; `obol stack up --reset-defaults` / `obol upgrade --reset-defaults` take the new defaults after backing edits up to `$CONFIG/defaults.bak.<ts>/`. k3s backend: `.k3s.pid` holds `<pid> <starttime>` of the k3s server; nothing is signalled unless `/proc` still matches. |
| `obol stack down` | `k3d cluster stop` (preserves config + data; if stop fails, deleting the cluster needs a TTY confirm, else it errors with `k3d cluster delete <name>` / `obol stack purge`) |
| `obol stack purge [-f]` | Delete config; `-f` also deletes root-owned PVCs; `-f` offers a full `stack export` first. A stopped/unreachable cluster (can't check what's live) needs a confirm or `--yes` |
| `obol stack export` | Full backup archive: config dir (minus kubeconfig; includes `defaults/` + `defaults.obol-new/` + the defaults manifest so hand-edits survive), agent data dirs (brains + keystores, deployments quiesced for consistency), encrypted wallet backups, etcd-drift resources (Agent CRs, ServiceOffers, LiteLLM/eRPC CMs). `internal/stackbackup/` Wallets: every Hermes (and leftover OpenClaw) wallet goes to `wallets/<ns>.json|.enc`, read through the k3d node when the host keystore dir (owned by the signer's UID 65532) isn't readable — so export needs the cluster running; an uncapturable wallet is reported as NOT in the archive. |
| `obol stack import <archive>` | One command: restore host state (absolute paths re-pointed to this host) → `stack up` via the shared `runStackUp` path when the cluster isn't running → re-apply CRs/CMs + re-sync agents. Over a fresh `init`/`up` pass `--force`; an EMPTY pre-import cluster of the replaced stack is deleted (frees ingress ports), a populated one never is; another stack's cluster behind a stale kubeconfig is left untouched (`internal/stackbackup/identity.go`). `--cluster-only` re-applies only. PurchaseRequests/buyer auths intentionally not restored (auths expire) An archive's defaults tree replaces the local one (a hand-edited local tree is moved to `defaults.bak.<ts>` first). In every mode, a keystore that `data/` didn't restore is re-created from `wallets/` after decrypting it in-process and matching the derived address (`--passphrase`, else a TTY prompt, else a loud NOT-restored with the manual `obol agent wallet restore` command); the remote-signer chart's init container chowns it to 65532. |

k3d: 1 server, ports `80:80` + `8080:80` + `443:443` + `8443:443`, image `rancher/k3s:v1.35.10-k3s1`.

**Local access**: macOS port 80 privileged — may not bind without root. Always use `http://obol.stack:8080/` (not `http://obol.stack/`). Port 8080 maps to same Traefik load balancer as port 80.

### Dev Registry Cache

`OBOL_DEVELOPMENT=true` -> `obol stack up` ensures pull-through k3d registry caches and a local push target; wires new clusters to use them:

- `docker.io` -> `k3d-obol-docker-io.localhost:54100` (pull-through)
- `ghcr.io` -> `k3d-obol-ghcr-io.localhost:54101` (pull-through)
- `quay.io` -> `k3d-obol-quay-io.localhost:54102` (pull-through)
- `localhost:54103` -> `k3d-obol-local.localhost:54103` (local push target, no upstream proxy)

Generated k3d registry config written to `$OBOL_CONFIG_DIR/registries.yaml`. Cache data under `~/.local/state/obol/registry-cache/` by default, or under `OBOL_REGISTRY_CACHE_DIR` when set.

Nothing garbage-collects dev artifacts: `dev-<sha>` image tags, docker build cache, and the registry caches all grow unbounded. Prune with `just dev-prune` (stale dev tags + dangling images + build cache) and `just dev-prune-registries` (wipes mirror caches; recreated on next `stack up`) — details in the obol-stack-dev skill.

Front-end (in-repo at `web/frontend`, pnpm): `just dev-frontend` builds it with the stack's dev image tag, **imports into the active k3d cluster** (`k3d image import`), and restarts the frontend pod. `just dev-frontend-rebuild` forces `docker build --no-cache`; `just dev-frontend-reset` runs `obol stack up`. `OBOL_DEVELOPMENT=true obol stack up` also builds it (alias `frontend`). Published by `docker-publish-frontend.yml` as `ghcr.io/obolnetwork/obol-stack-front-end`, pinned like the x402 images.

### Local frontend development

**Two ways to run the UI:**

| Mode | URL | When |
|------|-----|------|
| In-cluster (recommended) | `http://obol.stack:8080` | Stable Prometheus/disk metrics; no port-forwards |
| Host `pnpm --dir web/frontend dev` | `http://obol.stack:3000` | Fast React HMR; needs kubeconfig + optional Prometheus/eRPC port-forwards (see `web/frontend/.env.example`) |

**Single cluster when dev-building from this repo** — copy `.envrc.local.example` → `.envrc.local` and `source` it (or `direnv allow`). This sets `OBOL_CONFIG_DIR=$HOME/.config/obol` so `obol kubectl` / `just dev-frontend` hit your real stack instead of spawning a second `.workspace` cluster.

```bash
cd obol-stack && source .envrc.local
just dev-frontend   # after UI code changes (web/frontend)
open http://obol.stack:8080
```

**k3d vs `obol stack up`:** `k3d cluster start` only powers Docker containers + API. `obol stack up` deploys Helm infra, agents, tunnel replay, etc. Use k3d directly only for loadbalancer/port emergencies; otherwise `obol stack up`.

**Stale frontend image symptoms:** build log shows all `CACHED` layers → use `dev-frontend-rebuild`; rollout succeeds but UI unchanged → `k3d image import` (now automatic in `just dev-frontend`).

Caveats:
- Pull-through caches don't help host `docker build` flows — `k3d image import` bypasses registries entirely. The local push target is what speeds up local-build redeploys.
- Registry --registry-use wiring only happens during cluster creation. Recreate the cluster (`obol stack down && obol stack up`) to pick up new registry entries in an existing cluster.

## LLM Routing

**Host reachability** — only Traefik-published routes accessible via `obol.stack:8080`. Everything else ClusterIP, needs `kubectl port-forward`:

| Service | How to reach from Mac host |
|---------|---------------------------|
| Traefik ingress (frontend, eRPC, x402 routes) | `http://obol.stack:8080/...` |
| LiteLLM (`llm` ns, port 4000) | `kubectl port-forward svc/litellm 14000:4000 -n llm` → `http://127.0.0.1:14000` |
| x402-buyer (own Deployment + Service, port 8402) | `kubectl port-forward -n llm svc/x402-buyer 18402:8402` → `http://127.0.0.1:18402` |

**Never call `http://obol.stack:8080/v1/...`** — Traefik has no `/v1` route, returns frontend 404.

**x402-buyer is distroless** — no `wget`, `curl`, or shell. Use port-forward (`svc/x402-buyer`), not `kubectl exec`.

**LiteLLM gateway** (`llm` ns, port 4000): OpenAI-compatible proxy → Ollama/Anthropic/OpenAI. ConfigMap `litellm-config` (YAML config.yaml with model_list), Secret `litellm-secrets` (master key + API keys). Auto-configured with Ollama models during `obol stack up` (no manual `obol model setup`). `ConfigureLiteLLM()` patches config + Secret + restarts or hot-adds via LiteLLM model API. Paid remote inference: Obol LiteLLM fork + standalone `x402-buyer` Deployment, with static `paid/*` → `openai/*` → `http://x402-buyer.llm.svc.cluster.local:8402/v1` route (wildcard catch-all, requires >=1 concrete `paid/<model>` entry to be useful). Hermes uses provider `"custom"` pointed at `http://litellm.llm.svc.cluster.local:4000/v1`;

**LLM metrics**: LiteLLM's `prometheus` callback is on (`litellm_settings` in `llm.yaml`; `model.EnsureLiteLLMObservability` adds it to existing configs on stack up / model writes — keep both in sync, `TestLLMTemplateObservabilitySettingsMatchGo`). ServiceMonitor scrapes `:4000/metrics/` unauthenticated (ClusterIP only). Dashboard `/grafana/d/obol-llm` (TTFT, decode tok/s, latency, errors per model + `api_base`), rules `obol:llm_*`, benchmark load `flows/llm-bench.sh`; details in `docs/observability.md` "LLM performance".

**Auto-configuration**: `obol stack up` → `autoConfigureLLM()` detects host Ollama models, patches LiteLLM config. Cloud providers are configured with `obol model setup` and replayed from the recorded model config.

**BYOK cloud providers** (easiest getting-started path) — provider knowledge is a single registry in `internal/model/model.go` (`knownProviders` / `ProviderInfo` with `Mode`/`BaseURL`/`Default`/`KeyURL`/`JoinURL`/`Free`); adding a provider is one row, no per-provider switch. `KeyURL` is the API-key dashboard (assumes account); optional `JoinURL` is a new-user landing page (may carry a referral tag) used in preference to `KeyURL` for browser-open and "new to X? Sign up" hints. Built-in: `anthropic`, `openai`, `ollama` (native/local) + OpenAI-compatible aggregators `venice`, `openrouter`, `nvidia`, `gmi`, `novita`, `huggingface` (`Mode=openai-compatible` → `model_list` entry `openai/<id>` + explicit `api_base` + key from the provider's env var; no wildcard). When `--model` is omitted, setup uses the registry `Default` or lists the live `GET <base>/v1/models` (TTY picker / non-TTY error naming real ids). `--free` seeds the curated free-tier model snapshot (currently OpenRouter only) intersected against the live `/v1/models` response to drop rotated-out ids; auto-applied for `openrouter` when no `--model` is passed.

Single front door: `obol model setup` (engine: `setupCloudProvider` in `cmd/obol/model.go`). Interactive picker defaults to OpenRouter — `obol model setup` with no flags walks a TTY user through provider pick → browser open at `JoinURL`/`KeyURL` → key prompt → free-roster seeding. Scriptable variant: `obol model setup --provider <id> --api-key <key>`. Unlisted endpoints: `obol model setup custom --endpoint … --model …`. `obol buy inference <provider>` is reserved for future credit top-ups against remote providers; today it errors with a redirect to `obol model setup`. `obol buy inference [<seller-url>]` (URL or no arg) is the **x402 crypto-paid seller** path — unchanged.

```bash
obol model setup                                       # interactive; default = openrouter + free roster
obol model setup --provider venice                     # opens https://venice.ai/chat?ref=ZynMuD (TTY) + prompts for key
obol model setup --provider venice --api-key $VENICE_API_KEY   # scriptable / CI
obol model setup --provider openrouter --model openrouter/auto # paid OpenRouter (skips free-roster seeding)
```

**External OpenAI-compatible LLM** (vLLM / sglang / mlx-lm / remote GPU) — canonical user flow, no ConfigMap surgery:

```bash
obol stack up       # cluster + base infra (auto-config picks up host Ollama if present)

# Hermes picks first chat-capable entry in LiteLLM's model_list as default.
# Order is source of truth — see internal/model/rank.go (Rank(): preserves
# model_list order, only demotes embedding-only entries past chat-capable).
# Auto-detect prepends host Ollama → they win unless (a) or (b).

# (a) Drop auto-detected Ollama entries:
obol model remove qwen3.5:9b
obol model remove qwen3.5:4b

obol model setup custom \
    --endpoint http://192.168.18.23:8000/v1 \
    --model qwen36-deep
# setup custom validates endpoint, patches LiteLLM, calls
# syncAgentModels -> hermes.Sync -> rewrites agent deployment files.
# No manual restart needed.

# (b) Keep Ollama, promote custom entry to head:
obol model prefer qwen36-deep
obol model sync

obol model list       # confirm head of model_list
obol model status     # show provider state
```

Flow scripts (`flows/lib.sh:route_llm_via_obol_cli`) wrap this behind `OBOL_LLM_ENDPOINT` / `OBOL_LLM_MODEL` / `OBOL_LLM_API_KEY` env vars for smoke-test GPU targeting.


## Standalone Inference Gateway

`obol sell inference` — standalone OpenAI-compatible HTTP gateway with x402 payment gating in front of a host inference server (Ollama, vLLM, ...), for bare metal.
Key code: `internal/inference/{gateway,store,detect}.go`. Descriptors persist under `<config>/inference/<name>/config.json` with `mode: standalone`; descriptors without it (old cluster-routed or `--vm`/`--tee` ones) are `LegacyClusterRouted()`: skipped on resume with a warning (incl. any still-running old gateway PID) and tombstoned by `obol sell delete`, which also removes their host Service/Endpoints.

## Agent Runtimes & Skills

**Hermes** — stack-managed default runtime. `GATEWAY_ALLOW_ALL_USERS=false` for the default agent and CRD sub-agents: obol wires no messaging platforms; an operator who connects one sets that platform's allowlist. Agents with a wallet aren't Ready until their remote-signer Deployment is (`WaitingForSigner`); `wallet.create` is one-way (CEL) — delete the Agent instead. PurchaseRequests drop to Ready=False `BuyerUnavailable` while the buyer's `/status` fails.

| Item | Value |
|------|-------|
| State dir | `applications/hermes/obol-agent` |
| Namespace | `hermes-obol-agent` |
| Service / Deployment | `hermes` |
| ConfigMap | `hermes-config` |
| PVC host path | `$DATA_DIR/hermes-obol-agent/hermes-data/.hermes` |
| Skills path (pod) | `/data/.hermes/obol-skills` (`OBOL_SKILLS_DIR` env, `skills.external_dirs`) |

**Hermes image** (`nousresearch/hermes-agent:v0.23.4`, pinned in `internal/hermes/hermes.go` `defaultImage` and `internal/serviceoffercontroller/agent_render.go` `defaultHermesImage`, bumped together; `OBOL_HERMES_IMAGE` overrides the master agent only): upstream switched from calendar tags (`v2026.9.24`) to semver in Oct 2026; renovate allows only plain `vX.Y.Z` (never `canary.*`, `rc.*`, `-desktop`, per-arch, `stable`/`latest`). obol bypasses the image's s6 entrypoint (`command: /opt/hermes/.venv/bin/hermes`, a symlink to `/opt/hermes/libexec/hermes`), so nothing the image's cont-init does (UID remap, config seeding, skills sync) runs. v0.2x images no longer bake `HERMES_DISABLE_LAZY_INSTALLS=1` and default `security.allow_lazy_installs: true` (boot spawns a "default plugins" install from the live remote catalog into the PVC), so every Hermes container sets the env itself (`TestGenerateValues_DisablesLazyInstalls`, sub-agent env test). Since v0.22 Hermes is "one gateway per host" (host lock + rendezvous record under `$HOME/.local/state/hermes/gateway-locks`, on the PVC here; control socket `gateway.sock` in HERMES_HOME); the gateway and dashboard containers share that dir but not a PID namespace, so liveness is proved by pid + process-start fingerprint (stale across restarts). The tirith scanner left Hermes in v0.22.0, so obol no longer renders `command_allowlist: [tirith:lookalike_tld]` and drops it from existing configs on sync (`retiredAllowlistEntries`). Upstream config keys worth knowing (none rendered by obol yet; `mergePreservedHermesConfigKeys` keeps only `command_allowlist`, so operator-set blocks below are overwritten on sync): `auxiliary.<task>.{provider,model,base_url,api_key,timeout,reasoning_effort,extra_body}` for tasks `compression`, `approval`, `vision`, `mcp`, `title_generation`, `curator`, `background_review`, `group_router`, ...; `delegation.{model,provider,base_url,api_key,api_mode,reasoning_effort,max_concurrent_children,max_spawn_depth}` plus `delegation.backend`/`delegation.backends` (pluggable since v0.23.0); `cron.model`/`cron.model_provider`; `fallback_providers`, `providers`; `mcp.discovery_concurrency`; `mcp_servers.<name>.{tool_costs,spend_limit,cost_unit}` (v0.23.0: a call past `spend_limit` asks for an explicit yes even under `approvals.mode: off`, so never set it on a paid sub-agent's MCP server: nobody can answer and the paid request stalls).

**Obol skills** (`internal/agentskills`): two tiers. **Built-in** = the 11 skills embedded in the binary (`internal/embed/skills/`: agent-factory, buy-x402, discovery, ethereum-local-wallet, ethereum-networks, ethereum-reference, inspect, obol-stack, sell, sub-agent-business, swap), always installed; `ethereum-reference` is the ten former reference skills as one (one description, topic guides under `<topic>/GUIDE.md`); adding one grows every agent's per-turn context, so `TestGetEmbeddedSkillNames` pins the exact set. **Opt-in** = skills from a pinned ObolNetwork/skills release (`agentskills.Release` + `ContentSHA256`, a digest of the extracted `skills/` tree, not the tarball; bump both, get the digest with `OBOL_SKILLS_VERIFY_PIN=1 go test -run TestPinnedRelease ./internal/agentskills`), e.g. `distributed-validators`. Default agent: `obol agent skills add|remove` records them in `$CONFIG_DIR/skills/<agent>.yaml`; sub-agents: `obol agent update <name> --skills +x` (Agent.spec.skills). Downloads are cached in `$STATE_DIR/skills/<release>/`; `OBOL_SKILLS_SOURCE=<skills checkout>` uses local, unreleased skills. Sync writes `obol-skills/.obol-managed` and removes only skills obol installed (or `agentskills.Retired` on the first sync), never hand-placed ones; offline, built-ins still sync and opt-in copies are kept (`PartialError` → warning).

**Sell skill** (`internal/embed/skills/sell/`): ServiceOffer CRUD, controller waiting, `/skill.md` publication; the guided end-to-end walkthrough (former monetize-guide) is `sell/references/monetize-guide.md`.

**Remote-signer wallet**: keypair + Web3 V3 keystore crypto lives in `internal/keystore` (shared by `internal/hermes`, `internal/serviceoffercontroller` sub-agent wallets via `keystore.GenerateInMemory`; interop with go-ethereum's decoder pinned by `TestEncryptV3InteropGeth`). Runtimes provision it as secp256k1 → V3 keystore → remote-signer REST API at port 9000 in same ns.

## Buyer (x402-buyer)

`x402-buyer` — lean Go service for buy-side x402 payments using pre-signed ERC-3009 authorizations. Standalone Deployment + ClusterIP Service `x402-buyer.llm.svc:8402` (was a litellm sidecar; split out so LiteLLM stays stateless and rolls with `maxUnavailable: 0` — issue #321). Agent `buy.py` signs auths locally → `PurchaseRequest`; controller writes per-upstream buyer config/auth files into buyer ConfigMaps, keeps LiteLLM routes in sync. Endpoints: `/status`, `/healthz`, `/metrics`, `/admin/reload`; metrics scraped via `PodMonitor`. Zero signer access, bounded spending (max loss = N × price).

Settlement lifecycle (cluster-routed paid flow):
- Traefik/x402-verifier stays on the verify-only path (`verifyOnly: true`).
- `x402-buyer` retries with `X-PAYMENT`; the seller gateway (`HandleProxy`) settles via facilitator `/settle` only after a `<400` upstream response — and, on chat-shaped routes, only when the reply delivered content or tool calls (pitfall 23). Non-SSE receipts ride headers; SSE receipts ride trailers.
- Pre-signed auth is persisted as consumed after a successful paid upstream response. `X-PAYMENT-RESPONSE` is optional metadata from settlement-aware seller paths; the buyer sidecar still passes through the upstream response when that header is absent (a 2xx without it — e.g. an unsettled empty reply, `X-Payment-Settled: false` — is logged "auth consumed without observed settlement").

Supported paths:
- For cluster-routed paid traffic, use `x402-buyer`.
- For direct raw `X-PAYMENT` buyers, use standalone `obol sell inference`.
- Do not treat raw direct `X-PAYMENT` through Traefik ForwardAuth as a supported production payment path.

Key code: `cmd/x402-buyer/`, `internal/x402/buyer/`, `internal/x402/forwardauth.go`.

## Development Constraints

1. **Absolute paths required** — Docker volume mounts need absolute paths (resolved at `obol stack init`)
2. **Two-stage templating** — Stage 1 (CLI flags) → Stage 2 (Helmfile); separation is critical
3. **Unique namespaces** — each deployment must have unique namespace
4. **`OBOL_DEVELOPMENT=true`** — required for `obol stack up` to auto-build local images: `x402-verifier`, `serviceoffer-controller`, `x402-buyer`, `job-broker`, `demo-server`, `obol-stack-public-storefront` (`public-storefront` alias accepted), `obol-stack-front-end` (`frontend` alias). Images are tagged `dev-<12-char HEAD sha>` of the git checkout you run `obol` from (`defaults.DevImageTag`), so **committing rebuilds automatically** (new tag) and a warm run on the same commit reuses the images. **Uncommitted edits reuse the committed tag** — force them with `OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES`: `true`/`all` = every image; comma list (e.g. `x402-verifier,serviceoffer-controller`) = only those (prefer this — only rebuild what you touched); unset = reuse. "Local dev images ready" surfaces when nothing was rebuilt. Good practice before a dev bring-up — rebuild the CLI too, from the same checkout:

   ```bash
   cd <obol-stack> && git pull --ff-only
   go build -o .workspace/bin/obol ./cmd/obol
   OBOL_DEVELOPMENT=true .workspace/bin/obol stack up
   # uncommitted changes to e.g. the controller only:
   OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES=serviceoffer-controller OBOL_DEVELOPMENT=true .workspace/bin/obol stack up
   ```

   Old `dev-<sha>` tags accumulate — `just dev-prune` (see Dev Registry Cache).
5. **Root-owned PVCs** — `-f` flag required to remove in `obol stack purge`
6. **Narrow review boundaries** — for controller/RBAC/payment changes, spell out exact security and user-journey invariants before editing or delegating; broad review prompts have previously missed test drift

### Pitfalls

**First diagnostic when release-smoke goes red**: confirm what is actually deployed before reading verifier code. A `503 Payment verification failed` from Traefik is almost never a real verifier bug — it is usually one of pitfalls 9–13 below.

```bash
kubectl get deploy -n x402 x402-verifier -o jsonpath='{.spec.template.spec.containers[*].image}'
kubectl get deploy -n x402 serviceoffer-controller -o jsonpath='{.spec.template.spec.containers[*].image}'
kubectl get deploy -n llm  litellm -o jsonpath='{.spec.template.spec.containers[*].image}'
```

A registry digest pin instead of `:latest` on the verifier means your dev rewrite was bypassed (pitfall 9).

1. **Kubeconfig port drift** — k3d API port can change between restarts. Fix: `k3d kubeconfig write <name> -o .workspace/config/kubeconfig.yaml --overwrite`
2. **Agent RBAC binding empty** — `obol-agent-monetize-rbac` (`openclaw-monetize-*-binding`, Hermes SA) may have empty subjects if `obol agent init` races with k3s manifest apply. Re-run `obol agent init`.
3. **ConfigMap propagation** — ~60-120s for k3d file watcher; force restart for immediate effect
4. **ExternalName services** — do not work with Traefik Gateway API; use ClusterIP + Endpoints
5. **eRPC `eth_call` cache** — default TTL is 10s for unfinalized reads; `buy.py balance` can lag behind an already-settled paid request for a few seconds
6. **`/v1` required in EVERY `openai/` `api_base`** — LiteLLM's OpenAI provider does NOT append `/v1` to a bare `api_base`; it POSTs `<api_base>/chat/completions` verbatim. Applies to the `paid/*` buyer route (`...:8402/v1`), `obol model setup custom` endpoints (validation enforces it by probing `<endpoint>/chat/completions`), AND local-server auto-discovery (fixed in #745 — discovery previously registered bare bases). The invariant lives on `buildCustomEndpointEntryWithOptions` (internal/model/model.go); buyer-side tooling uses the OPPOSITE convention (base without `/v1`, appends the full path — `buyprompts.ChatCompletionsURL`). Full producer/consumer audit: #745. Type-level enforcement tracked in #746.
7. **LiteLLM restart is fallback, not the default buy path** — the validated happy path is `buy.py buy`/`process --all`/same-name top-up without a manual LiteLLM restart. Controller hot-add/hot-delete + buyer reload is expected to make `paid/<model>` appear and disappear in place. If a paid alias still fails after controller reconciliation and buyer sidecar reports the upstream, restart LiteLLM as a fallback investigation step. Reloader watches ONLY `litellm-secrets` (key rotation needs a pod replacement; it rolls gaplessly via RollingUpdate maxUnavailable:0). It must NOT watch `litellm-config` — model_list changes are hot-applied via /model/new//model/delete and a CM-triggered rollout would gap inference (issue #321); `obol model status` surfaces CM-vs-router drift if a hot call silently failed. Buyer CM writes (top-ups/refills) hot-reload via `/admin/reload` with no restart — do not add the buyer CMs to any Reloader annotation.
8. **x402-verifier CA bundle missing → TLS failure** — The `x402-verifier` image is distroless (no CA store). The `ca-certificates` ConfigMap in `x402` namespace must be populated from the host CA bundle or the verifier cannot TLS-verify calls to the facilitator (`https://x402.gcp.obol.tech`), causing `x509: certificate signed by unknown authority` on every payment. **Fixed**: `obol stack up` calls `x402verifier.PopulateCABundle` after infrastructure deployment; `obol sell http` calls it before creating the ServiceOffer. If `Payment verification failed` errors still occur, check verifier logs for the x509 error and repopulate manually: `kubectl create configmap ca-certificates -n x402 --from-file=ca-certificates.crt=/etc/ssl/cert.pem --dry-run=client -o yaml | kubectl replace -f -`
9. **`EnsureVerifier` overwrites helmfile's image pin under `OBOL_DEVELOPMENT=true`** — `internal/x402/setup.go` reads embedded `x402.yaml` (hard-coded image pin) and `kubectl apply`s it. Without an in-memory rewrite this overwrites the helmfile-managed `:latest` deployment with the embedded pin → every source change to the verifier silently bypassed. Fix shipped in `5a10fb8` (rewrites pins in-memory before apply); structural regression test: `internal/x402/setup_structure_test.go` (`TestEnsureVerifier_NoInlineRegex`). **If you add a new component installed via `kubectl apply` of an embedded manifest**, give it the same dev-rewrite treatment.
10. **CAIP-2 vs legacy chain id form mismatch** — `RouteRule.Network` is normalized to CAIP-2 (`eip155:84532`) at one boundary, but `internal/x402/chains.go::ResolveChainInfo` must know both that form and the legacy alias (`base-sepolia`). If only one is registered, `matchPaidRouteFull` returns 404 silently on every paid request. When adding a new chain, register both the legacy alias and `CAIP2Network` in every `case` arm.
11. **anvil `--prune-history` is enable-pruning, not retention** — passing it to anvil drops historical state needed by the local x402-rs facilitator's `eth_getStorageAt`, surfacing as `state at block #N is pruned` and a misleading `503 Payment verification failed`. Never pass `--prune-history` to anvil. Also bind anvil with `--host 0.0.0.0` so in-cluster eRPC can reach it via `host.k3d.internal:8545` (loopback-only is the silent-503 case).
12. **Combo-form image-pin regex** — `internal/embed/infrastructure/...` may pin images as `<image>:<tag>@sha256:<digest>`. The dev-rewrite alternation in `internal/defaults/defaults.go` must list the longest form first (`:tag@sha256:digest` | `@sha256:digest` | `:tag`), or only the `:tag` portion gets rewritten, the `@sha256:` survives, and Docker honors the digest over the tag → local build silently bypassed. Test: `internal/defaults/defaults_test.go`.
13. **Free-tier Base Sepolia RPC throttling** — `drpc.org`, `sepolia.base.org`, and similar free-tier endpoints return HTTP 408 under release-smoke load (multiple anvil forks + balance reads + receipt scans). Flow-11 step 8 / flow-13 facilitator-reachability / flow-14 balance reads all start failing intermittently. Set `BASE_SEPOLIA_RPC=https://lb.drpc.live/base-sepolia/<paid-token>` or `ALCHEMY_BASE_SEPOLIA_API_KEY=<key>` in `.env`. `flows/release-smoke.sh` runs `warn_unpaid_base_sepolia_rpc` preflight; `cmd/obol/network.go::redactRPCURL` and `flows/lib.sh::scrub_secrets` collapse paid-RPC URLs to `[REDACTED].<domain>/[REDACTED]` so logs only ever surface the provider.
14. **First-request flake on freshly-deployed verifier** — the first request after `x402-verifier` becomes Ready can return an empty body / Bad Gateway from Traefik because the HTTPRoute is wired but the verifier's serviceoffer-source watcher has not loaded the route yet. `flows/flow-07-sell-verify.sh` and `flows/flow-08-buy.sh` wrap the 402-body fetch in a 12x5s retry loop. Do not extend retry loops elsewhere to mask intermittents — this one is a real first-request race.

15. **"0 spent" is not proof no money moved** — an error response (>= 400) carrying `X-PAYMENT-RESPONSE` with a tx hash means the facilitator settled on-chain and THEN failed; the buyer marks that auth consumed, buy.py prints a settled-on-chain warning. Chain is canonical; see `docs/observability.md` ("Verify settlement against the chain").
16. **Clusters created on <= v0.10.0-rc12 keep hostPath-typed PVs** — kubelet ignores `fsGroup` there, and v0.10.0's non-root pods (UID 1000, no chown inits) cannot read the legacy 10000-owned data. Symptom after ANY chart re-render (`agent sync`, model sync, tests that sync): `Init:CrashLoopBackOff` with `mkdir /data/.hermes: Permission denied`. Supported path: recreate the cluster (`obol stack export` -> recreate -> `import`); full steps in the v0.10.0 release notes (Breaking changes). Non-destructive workaround: `docker exec <k3d-node> chown -R 1000:1000 /data/<ns>/hermes-data` then delete the pod.
17. **EIP-7702-contaminated test accounts on a Base Sepolia fork** — standard anvil/hardhat accounts #1–#9 (the `test test ... junk` mnemonic) carry EIP-7702 delegation code (`0xef0100…`) from real-chain 7702 experiments on Base Sepolia. Base-Sepolia USDC is FiatTokenV2_2, which verifies EIP-3009 via `SignatureChecker.isValidSignatureNow` — any `from` with code routes to EIP-1271 `isValidSignature` and ignores a perfectly valid ECDSA signature, reverting `FiatTokenV2: invalid signature` (surfacing as facilitator 503 / `unexpected_error`). The buyer/`from` MUST be a freshly generated EOA (account #0 happens to be clean; payTo with code is fine — only the signer is checked). This is why flow-08 funds the agent's generated wallet, and why `flow-17-sell-mcp.sh` generates fresh buyer + seller keys and preflights `cast code "$BUYER_ADDR" == 0x`.
18. **x402 SDK signs `validAfter = now` with no past buffer** — the `x402-foundation/x402/go` client sets EIP-3009 `validAfter` to wall-clock now. An anvil fork's `block.timestamp` is pinned to the forked block and lags real time the longer the fork has been up, so verify/settle revert `FiatTokenV2: authorization is not yet valid`. In a normal release-smoke run flow-17 follows flow-10 immediately so the gap is tiny; flow-17 still defends with `cast rpc evm_setNextBlockTimestamp $((now+30)) && evm_mine` right before the paid call. (obol's own buy.py uses a past buffer and isn't affected.)
19. **`obol sell info set` times out but profile CM updated** — the dev CLI wrote `x402/obol-storefront-profile` but the in-cluster `serviceoffer-controller` is still on an image that publishes `/api/services.json` as a bare `services[]` array (no `displayName` envelope). Symptom: `configmap/obol-storefront-profile configured` then `timed out waiting for controller to publish /api/services.json`; `kubectl get cm -n x402 obol-skill-md -o jsonpath='{.data.services\.json}'` starts with `[` not `{`. Fix: rebuild + import + restart `serviceoffer-controller` (see `sell info` bullet above). `obol stack up` with a warm cache (`built == 0`) does not pick up controller source changes unless `OBOL_FORCE_REBUILD_LOCAL_DEV_IMAGES=serviceoffer-controller`.
20. **402 page silently falls back to JSON when the template errors** — `sendPaymentRequiredHTML` swallows template-exec errors and re-sends the JSON body, so referencing a field in `payment_required.html` that isn't in the render's data struct doesn't crash anything: browsers just start getting JSON. Symptom: `Content-Type: application/json` on an `Accept: text/html` request. Any template-field addition needs the struct field added in `paymentrequired.go` AND a test asserting the HTML branch still renders (the existing branding tests check Content-Type/markup).
21. **`html/template` rejects `data:` URIs in URL contexts (`#ZgotmplZ`)** — inline logos/favicons from `sell info set --logo-file` are `data:image/...;base64` URIs; interpolating them into `src=`/`href=` via a plain string yields the literal `#ZgotmplZ` (broken image). Branding asset URLs must go through `storefront.SafeAssetURL` (validates http(s)/`data:image` then returns `template.URL`); regression test `TestPaymentRequiredHTML_InlineDataURILogo`.
22. **Poisoned LiteLLM model group — intermittent 404 `{'detail': 'Not Found'}` on ~50% of requests** — two `model_list` deployments share a `model_name` but disagree on `api_base` (one with `/v1`, one without); LiteLLM shuffles between them and does not retry a 404. Historic cause: auto-discovery registering the same host endpoint that `obol model setup custom` later added correctly (#745). Diagnosis: compare the router's live view (`GET /model/info`) against the `litellm-config` CM — the drift checker compares model NAMES only and cannot see divergent `api_base` (#746). The vLLM access log is decisive: alternating `POST /chat/completions 404` / `POST /v1/chat/completions 200`.
23. **Buyer disconnect / empty 200 ≠ value (zombie settlement, #821)** — a client abort routinely does NOT propagate past cloudflared; the upstream agent can finish 2xx and older seller builds still called `/settle` → buyer debited while the UI showed failure (Bankr ~30s retries ×3 on-chain, 2026-08-05). Likewise an agent whose LLM failed can answer `200` with an empty reply (#821, charged on Base mainnet). `settlementInterceptor` (`internal/x402/forwardauth.go`, judging in `delivery.go`): SSE settles only in `finalize()` and skips `/settle` on canceled context, **client Write errors** (broken pipe) or zero body bytes. With `ForwardAuthConfig.SettleOnDelivery` — default-on in `HandleProxy` for POSTs to inference/agent offers and http offers fronting LiteLLM (`settlesOnDelivery`), and in the standalone inference gateway — it also skips a stream with no content/tool-call delta (role-only + `[DONE]`; bytes are tapped, never delayed), and HOLDS non-SSE status+body (cap 4 MiB; over it, settles at that point as before) to skip a zero-byte body or a chat completion with no content, reasoning or tool calls; non-chat bodies fail open. `Flush` is gated while held — `ReverseProxy` flushes every `ContentLength=-1` reply before its first byte, which would commit an implicit 200 and drop the receipt / 503-on-settle-failure. Skips count as `reason=upstream_no_value` + `upstream_failed_after_verify`, never `charged_requests`. Generic `sell http` byte proxies still settle eagerly on `WriteHeader(<400)`. See `docs/observability.md` ("External buyers (Bankr)"). Separately, Bankr auto-pay often fails verify with `facilitator_error` because it signs EIP-3009 `validAfter=now` (use past buffer + ≥180s timeout). Still keep paid agent runs SHORT (`Agent.spec.maxTurns`) inside the tunnel window. Concurrency: Hermes `max_concurrent_runs` / `Agent.spec.maxConcurrentRuns` must stay coherent with edge `spec.limits.maxInFlight`; 4xx is never settled.

For a fuller debug catalog with symptom->fix mapping, see `.agents/skills/obol-stack-dev/references/release-smoke-debugging.md`.

For observability architecture decisions (Prometheus retention vs. on-chain canonical record, counter-reset semantics, recording-rule naming, label conventions, CRD versioning stance, `clamp_min` epsilon), see `docs/observability.md` — read this before adding a new metric, recording rule, or proposing counter persistence.

### Security: Tunnel Exposure

The Cloudflare tunnel exposes the cluster to the public internet. Only x402-gated endpoints and discovery metadata should be reachable via the tunnel hostname. Internal services (frontend, eRPC, LiteLLM, monitoring) MUST have `hostnames: ["obol.stack"]` on their HTTPRoutes to restrict them to local access.

**NEVER**:
- Remove `hostnames` restrictions from frontend or eRPC HTTPRoutes
- Create HTTPRoutes without `hostnames` for internal services
- Expose the frontend UI, Prometheus/monitoring, or LiteLLM admin to the tunnel
- Run `obol stack down` or `obol stack purge` unless explicitly asked

**Public routes** (no hostname restriction, intentional):
- `/services/*` — x402 payment-gated, safe by design
- `/.well-known/agent-registration.json` — ERC-8004 discovery
- `/skill.md` — machine-readable service catalog
- `/api/services.json` — service catalog envelope (`displayName`, `tagline`, `logoUrl`, theme/branding fields, `services[]`)
- `/.well-known/x402` — aggregate x402 discovery fallback (AgentCash/x402scan-style discovery convention; no secret material)
- `/` on tunnel hostname — public storefront landing page (Next.js)

### Security: Secrets & wallet keys

Wallet material = V3 keystores (`remote-signer-keystores/*.json`, `.private_keys/`), keystore passwords (`values-remote-signer.yaml`, `keystorePassword` in `obol-wallet-backup-*.json`), sub-agent `remote-signer-keystore` Secrets (in-cluster ONLY — no host copy), `obol stack export` archives (unencrypted unless `--passphrase`), tunnel connector tokens, `litellm-secrets`, `.env*`.

Write secrets only through `fsutil.WriteSecret` (temp file 0600 + rename, so an existing file's looser mode never survives); `stack import` restores files 0600 / dirs 0700 whatever the archive declares, and refuses to overwrite existing agent data dirs without `--force` (TTY: confirm, default No). Where it lives: host-side Hermes keystore under `$DATA_DIR/hermes-obol-agent/remote-signer-keystores/`, its password under `$CONFIG_DIR/applications/hermes/obol-agent/values-remote-signer.yaml` (prod = `~/.config/obol` + `~/.local/share/obol`; dev = `.workspace/config` + `.workspace/data`). Sub-agent wallets (`obol agent new --create-wallet`) exist only as k8s Secrets — deleting the cluster destroys them unless exported first.

**NEVER**:
- Print key material or passwords into the transcript (no `cat`/`jq .`/`head` on keystores, backups, or `kubectl get secret -o yaml` to stdout). Use metadata (`ls`, `stat`, `shasum`), `cp` to move, and for public fields (address) a program that prints only the address. Verify a backup by decrypting in-process and printing the derived address.
- Save key material, passwords, or secret file contents to memory, plans, gists, artifacts, PRs, issues, or shared session links.
- Commit, `git add -f`, or `git stash --all` wallet files; never `git clean -x/-X` (deletes the gitignored backups in the repo root).
- Run `obol stack purge`, `k3d cluster delete`, or `rm` on config/data dirs without first confirming every wallet has a verified backup (host keystore + password via `obol agent wallet backup`; sub-agents via `obol stack export` with the cluster RUNNING).
- Ignore a `Skipping cluster resources: kubeconfig reaches a different cluster` warning from `obol stack export`/`import` — with several stacks on one host a stale kubeconfig can reach another stack's k3d cluster (reused API port). Refresh the kubeconfig as the warning says and re-export; until then sub-agent wallets are NOT in the archive (`internal/stackbackup/identity.go`).

Enforced by `.claude/settings.json` (Read/Edit/Write deny) + `.claude/hooks/secret_guard.py` (Bash PreToolUse: deny readers/exfil/`git clean -x`, ask on purge/delete/secret dumps). `.gitignore` covers backups/exports/keystores. Recommended local `.git/hooks/pre-commit` blocks staged keystore/password content.

## Dependencies

| Package | Key Files | Role |
|---------|-----------|------|
| `cmd/obol` | `main.go`, `sell.go`, `network.go`, `agent.go`, `model.go` | CLI commands |
| `cmd/serviceoffer-controller` | `main.go` | ServiceOffer controller binary |
| `internal/config` | `config.go` | XDG Config struct |
| `internal/stack` | `stack.go` | Cluster lifecycle |
| `internal/network` | `network.go`, `erpc.go`, `rpc.go`, `parser.go` | Networks, eRPC, RPC gateway |
| `internal/monetizeapi` | `types.go` | Shared CRD types and GVR constants |
| `internal/serviceoffercontroller` | `controller.go`, `render.go` | ServiceOffer reconciliation controller |
| `internal/x402` | `config.go`, `setup.go`, `verifier.go`, `matcher.go`, `watcher.go`, `serviceoffer_source.go`, `source.go` | ForwardAuth verifier |
| `internal/x402/buyer` | `signer.go`, `proxy.go`, `config.go` | Buy-side sidecar |
| `internal/erc8004` | `client.go`, `types.go`, `abi.go` | ERC-8004 Identity Registry |
| `internal/agent` | `agent.go` | obol-agent singleton |
| `internal/model` | `model.go` | LiteLLM gateway configuration |
| `internal/keystore` | `keystore.go` | secp256k1 keygen, EIP-55, Web3 V3 keystore encrypt/decrypt |
| `internal/inference` | `gateway.go`, `store.go`, `detect.go` | Standalone x402 gateway |
| `internal/embed` | `embed.go` | Embedded assets (skills, infrastructure, networks) |

**Embedded assets**: `internal/embed/infrastructure/` (K8s templates), `internal/embed/networks/` (ethereum, aztec), `internal/embed/skills/` (11 built-in skills; reference/domain skills are opt-in from ObolNetwork/skills, see Obol skills above).

**Tests**: `cmd/obol/sell_test.go` (CLI flags), `internal/x402/*_test.go` (verifier, config, matcher, E2E), `internal/erc8004/*_test.go` (ABI, client), `internal/embed/embed_crd_test.go` (CRD+RBAC validation), `internal/inference/gateway_test.go`, `internal/serviceoffercontroller/*_test.go` (controller, render).

**Docs**: `docs/guides/monetize-inference.md` (E2E monetize walkthrough), `docs/guides/apps.md` (`obol app`, dv-pods in the stack), `README.md`.

**Deps**: Docker 20.10.0+, Go 1.27+. Installed by `obol` (obolup.sh runs `obol upgrade --tools-only`; sha256-verified from `internal/tools/manifest.yaml`): kubectl 1.37.2, helm 4.3.2, k3d 5.9.0, helmfile 1.8.4, k9s 0.51.0, helm-diff 3.15.15. Installed by obolup.sh itself, on consent: ollama 0.40.17 (see Host tools). Key Go: `urfave/cli/v3`, `dustinkirkland/golang-petname`, `coinbase/x402/go` (v2 SDK, v1 wire format).

## Related Codebases

These are sibling Git repositories that this stack integrates with. Set the env vars below to your local checkouts (or add a gitignored `CLAUDE.local.md` with absolute paths if you prefer).

| Resource | Repository | Env override |
|----------|------------|--------------|
| Docs | `ObolNetwork/obol-stack-docs` | `OBOL_DOCS_DIR` |
| LiteLLM (Obol fork) | `ObolNetwork/litellm` | `LITELLM_FORK_DIR` |
