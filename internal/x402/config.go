package x402

import (
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"

	"gopkg.in/yaml.v3"

	"github.com/ObolNetwork/obol-stack/internal/schemas"
)

// PricingConfig is the top-level configuration for the x402 ForwardAuth verifier.
// It defines global payment parameters and per-route pricing rules.
type PricingConfig struct {
	// Wallet is the USDC recipient address for all payments.
	Wallet string `yaml:"wallet"`

	// Chain is the blockchain network name (e.g., "base-sepolia", "base").
	Chain string `yaml:"chain"`

	// FacilitatorURL is the x402 facilitator service URL.
	FacilitatorURL string `yaml:"facilitatorURL"`

	// VerifyOnly skips blockchain settlement after successful verification.
	VerifyOnly bool `yaml:"verifyOnly"`

	// Routes defines per-route pricing rules. First match wins.
	Routes []RouteRule `yaml:"routes"`

	// AuthCaptureUnlock configures the optional paid agent-unlock endpoint.
	AuthCaptureUnlock *AuthCaptureUnlockConfig `yaml:"authCaptureUnlock,omitempty"`
}

// RoutePayment is one accepted payment option for a route — a single
// (price, payTo, network, asset) tuple. A route advertising N options emits
// N entries in the 402 accepts[] array; the buyer picks one and the verifier
// settles whichever was used. The fields mirror the per-payment subset of
// RouteRule so a single-payment route synthesizes one of these from its
// inline fields (see RouteRule.PaymentOptions).
type RoutePayment struct {
	Price                  string `yaml:"price"`
	PayTo                  string `yaml:"payTo,omitempty"`
	Network                string `yaml:"network,omitempty"`
	AssetAddress           string `yaml:"assetAddress,omitempty"`
	AssetSymbol            string `yaml:"assetSymbol,omitempty"`
	AssetDecimals          int    `yaml:"assetDecimals,omitempty"`
	AssetTransferMethod    string `yaml:"assetTransferMethod,omitempty"`
	EIP712Name             string `yaml:"eip712Name,omitempty"`
	EIP712Version          string `yaml:"eip712Version,omitempty"`
	PriceModel             string `yaml:"priceModel,omitempty"`
	PerMTok                string `yaml:"perMTok,omitempty"`
	ApproxTokensPerRequest int    `yaml:"approxTokensPerRequest,omitempty"`
	MaxTimeoutSeconds      int64  `yaml:"maxTimeoutSeconds,omitempty"`
}

// RouteRule maps a URL pattern to x402 payment requirements.
// Per-route fields (PayTo, Network) override the global PricingConfig values
// when set, enabling multiple ServiceOffers with different wallets/chains.
//
// The inline payment fields (Price, PayTo, Network, Asset*, …) describe the
// PRIMARY payment option and are always populated. Payments, when non-empty,
// holds every accepted option (incl. the primary as Payments[0]) so a single
// offer can be paid in multiple currencies/networks. Use PaymentOptions to
// read the effective list regardless of how the rule was built.
type RouteRule struct {
	// Pattern is a path matching pattern. Supports:
	//   - Exact match: "/health"
	//   - Prefix match: "/rpc/*" (matches /rpc/anything)
	//   - Glob match: "/inference-*/v1/*"
	Pattern string `yaml:"pattern"`

	// Price is the USDC amount per request (e.g., "0.0001").
	Price string `yaml:"price"`

	// Description is a human-readable label for this route (optional).
	Description string `yaml:"description"`

	// PayTo overrides the global wallet for this route (x402: payTo).
	// If empty, falls back to PricingConfig.Wallet.
	PayTo string `yaml:"payTo,omitempty"`

	// Network overrides the global chain for this route (human-friendly).
	// If empty, falls back to PricingConfig.Chain.
	Network string `yaml:"network,omitempty"`

	// AssetAddress overrides the default token contract address for this route.
	AssetAddress string `yaml:"assetAddress,omitempty"`

	// AssetSymbol records the token symbol used for this route.
	AssetSymbol string `yaml:"assetSymbol,omitempty"`

	// AssetDecimals overrides the token decimals for this route.
	AssetDecimals int `yaml:"assetDecimals,omitempty"`

	// AssetTransferMethod overrides the x402 transfer method for this route.
	AssetTransferMethod string `yaml:"assetTransferMethod,omitempty"`

	// EIP712Name overrides the EIP-712 domain name for this route's asset.
	EIP712Name string `yaml:"eip712Name,omitempty"`

	// EIP712Version overrides the EIP-712 domain version for this route's asset.
	EIP712Version string `yaml:"eip712Version,omitempty"`

	// UpstreamAuth is injected as the Authorization header on approved requests.
	// The shared seller gateway injects this header on approved upstream
	// requests. This lets the upstream (e.g., LiteLLM) authenticate the request
	// without exposing the key to buyers.
	UpstreamAuth string `yaml:"upstreamAuth,omitempty"`

	// UpstreamPaths, when set, is the exhaustive list of upstream sub-paths
	// (after StripPrefix) this rule may reach. Rules that inject a
	// privileged UpstreamAuth (the LiteLLM master key) set it so a buyer
	// can't use the injected credential on admin endpoints such as
	// /model/new or /key/generate. Matching is exact; see upstreamPathAllowed.
	UpstreamPaths []string `yaml:"upstreamPaths,omitempty"`

	// BodyPolicy names the request-body rewrite HandleProxy applies before
	// payment ("" = forward unchanged). BodyPolicyLiteLLM pins the JSON
	// "model" to Model so the seller, not the buyer, picks the model; see
	// applyBodyPolicy.
	BodyPolicy string `yaml:"bodyPolicy,omitempty"`

	// UpstreamURL is the in-cluster HTTP base URL for the protected upstream.
	// The shared seller gateway proxies matched paid routes to this target after
	// successful payment verification.
	UpstreamURL string `yaml:"upstreamURL,omitempty"`

	// StripPrefix is removed from the incoming request path before proxying to
	// the upstream. For ServiceOffers this is usually /services/<offer-name>.
	StripPrefix string `yaml:"stripPrefix,omitempty"`

	// PriceModel records which price field produced the enforced request price.
	// It is metadata only; the verifier always enforces Price.
	PriceModel string `yaml:"priceModel,omitempty"`

	// PerMTok stores the original per-million-token price when Price was
	// approximated for phase 1 request-based gating.
	PerMTok string `yaml:"perMTok,omitempty"`

	// ApproxTokensPerRequest stores the fixed token estimate used to derive
	// Price from PerMTok during phase 1.
	ApproxTokensPerRequest int `yaml:"approxTokensPerRequest,omitempty"`

	// OfferNamespace identifies the originating ServiceOffer namespace.
	OfferNamespace string `yaml:"offerNamespace,omitempty"`

	// OfferName identifies the originating ServiceOffer name.
	OfferName string `yaml:"offerName,omitempty"`

	// AgentModel is the LLM the agent is pinned to. Surfaced in the 402
	// response's `accepts[].extra.agentModel` so buyers see what's
	// powering the offer.
	AgentModel string `yaml:"agentModel,omitempty"`

	// AgentSkills is the skill allow-list this agent was deployed with.
	// Surfaced as `accepts[].extra.agentSkills`.
	AgentSkills []string `yaml:"agentSkills,omitempty"`

	// AgentRuntime is the runtime backing the agent ("hermes", etc).
	// Surfaced as `accepts[].extra.agentRuntime`.
	AgentRuntime string `yaml:"agentRuntime,omitempty"`

	// OfferType records the originating ServiceOffer.spec.type
	// (inference, http, agent, fine-tuning). The HTML 402 renderer uses
	// this to pick type-appropriate copy and Buy CTAs.
	OfferType string `yaml:"offerType,omitempty"`

	// Model is the upstream model identifier for inference and agent
	// offers. For type=inference it mirrors ServiceOffer.spec.model.name;
	// for type=agent it mirrors AgentResolution.Model. Surfaced in the
	// 402 page's primary Buy card so users can copy a fully-formed
	// `obol buy inference --model ...` command.
	Model string `yaml:"model,omitempty"`

	// MaxTimeoutSeconds is the per-request settle window advertised to
	// buyers (x402: maxTimeoutSeconds). Mirrors
	// ServiceOffer.spec.payment.maxTimeoutSeconds; 0 = use the verifier
	// default (DefaultMaxTimeoutSeconds). Streaming agent flows can need
	// minutes-to-hours here — operator-set values up to
	// MaxMaxTimeoutSeconds are honored verbatim.
	MaxTimeoutSeconds int64 `yaml:"maxTimeoutSeconds,omitempty"`

	// Payments is the full set of accepted payment options for this route.
	// When non-empty it is the source of truth for the 402 accepts[] array;
	// Payments[0] mirrors the inline fields above (the primary option).
	// Empty means a single-payment route described by the inline fields.
	Payments []RoutePayment `yaml:"payments,omitempty"`

	// Hostname is the originating offer's dedicated public origin (empty
	// for shared-origin offers). Requests arriving via that hostname have
	// their public paths rooted at "/" (Traefik rewrites them into the
	// /services/<name> path-world before this rule matches); the verifier
	// uses this to build public-facing URLs (SIWX sign-in, redirects)
	// without leaking the internal path prefix.
	Hostname string `yaml:"hostname,omitempty"`

	// Branding is the originating offer's per-origin identity override
	// (ServiceOffer.spec.branding), applied as a field-wise patch over
	// the storefront profile when rendering this rule's buyer-facing
	// pages (402 paywall, SIWX sign-in). Nil means storefront-wide
	// branding. Set for hostname-bound offers; also honored on their
	// shared-origin alias paths so one product renders one identity.
	Branding *schemas.StorefrontProfile `yaml:"branding,omitempty"`

	// Async marks a rule whose verified+settled requests are handed to the
	// job broker instead of the upstream: the broker snapshots the
	// request, answers 202 with a job id, and replays it upstream with no
	// client-facing deadline. Set on the paid rules of spec.async offers
	// AND on their synthesized free /jobs/* rules (both proxy to the
	// broker; the broker tells submits from job lookups by path).
	Async bool `yaml:"async,omitempty"`

	// BrokerURL is the job broker base URL for async rules.
	BrokerURL string `yaml:"brokerURL,omitempty"`

	// AsyncTTL is the job retention window advertised to the broker
	// (Go duration string, e.g. "72h").
	AsyncTTL string `yaml:"asyncTTL,omitempty"`

	// AsyncVisibility is the result-access mode: "payer" or "public".
	AsyncVisibility string `yaml:"asyncVisibility,omitempty"`

	// FreeQuota grants each SIWX-verified wallet this many free calls per
	// UTC day on a paid route before the 402 applies. Verifier-local
	// counters (reset on restart) — a giveaway, not a ledger.
	FreeQuota int64 `yaml:"freeQuota,omitempty"`

	// Gate is the route's gate class from the originating ServiceOffer's
	// route table: "paid" (default when empty — fail closed), "free", or
	// "auth". Free rules pass the payment gate entirely: HandleVerify
	// allows the request through and HandleProxy proxies to the upstream
	// without the payment middleware. Auth rules require a SIWX-verified
	// wallet (EIP-4361) instead of payment; the verified wallet is
	// forwarded upstream as X-Verified-Wallet. Both exist so an offer can
	// carve health checks, job status pages, and wallet-gated result pages
	// out of an otherwise paid prefix.
	Gate string `yaml:"gate,omitempty"`

	// Methods restricts this rule to the listed HTTP verbs (upper-case, e.g.
	// ["GET", "POST"]). Empty matches any HTTP method.
	Methods []string `yaml:"methods,omitempty"`
}

// IsFree reports whether this rule passes the payment gate. Only an
// explicit "free" gate is free — empty and unknown values gate as paid so
// a malformed rule never opens a free path.
func (r *RouteRule) IsFree() bool {
	return r.Gate == "free"
}

// IsAuth reports whether this rule is gated by SIWX wallet authentication
// instead of payment.
func (r *RouteRule) IsAuth() bool {
	return r.Gate == "auth"
}

// PaymentOptions returns the route's accepted payment options. When the
// multi-payment Payments slice is populated it is returned verbatim;
// otherwise a single option is synthesized from the inline (primary) fields
// for backward compatibility with single-payment routes and static
// pricing.yaml configs. The result always has at least one element.
func (r *RouteRule) PaymentOptions() []RoutePayment {
	if len(r.Payments) > 0 {
		return r.Payments
	}
	return []RoutePayment{{
		Price:                  r.Price,
		PayTo:                  r.PayTo,
		Network:                r.Network,
		AssetAddress:           r.AssetAddress,
		AssetSymbol:            r.AssetSymbol,
		AssetDecimals:          r.AssetDecimals,
		AssetTransferMethod:    r.AssetTransferMethod,
		EIP712Name:             r.EIP712Name,
		EIP712Version:          r.EIP712Version,
		PriceModel:             r.PriceModel,
		PerMTok:                r.PerMTok,
		ApproxTokensPerRequest: r.ApproxTokensPerRequest,
		MaxTimeoutSeconds:      r.MaxTimeoutSeconds,
	}}
}

// LoadConfig reads and parses a pricing configuration YAML file.
//
// Missing-file is intentionally tolerated and returns a zero-valued config
// with defaults applied (chain="base", facilitator=default). The verifier
// is increasingly run with `--route-source=kube`, where the static
// pricing.yaml is optional — Helm charts that don't ship one would
// previously crashloop the pod on startup; now the in-cluster watcher gets
// to populate routes from ServiceOffers and the file watcher quietly picks
// up the file later if it appears. Genuinely unreadable files (permission
// errors, IO failures) still surface as errors.
func LoadConfig(path string) (*PricingConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			log.Printf("x402-verifier: pricing config %s not found, starting with defaults (routes will populate from --route-source)", path)
			return defaultPricingConfig(), nil
		}
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}

	var cfg PricingConfig
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	// Apply defaults.
	if cfg.FacilitatorURL == "" {
		cfg.FacilitatorURL = DefaultFacilitatorURL
	}

	if cfg.Chain == "" {
		cfg.Chain = "base"
	}

	if err := ValidateFacilitatorURL(cfg.FacilitatorURL); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// defaultPricingConfig returns the zero-routes config used when no static
// pricing.yaml is present. Callers must still expect routes to arrive from
// whichever route source they configured (file watch, kube watcher, etc.).
func defaultPricingConfig() *PricingConfig {
	return &PricingConfig{
		Chain:          "base",
		FacilitatorURL: DefaultFacilitatorURL,
	}
}

// ValidateFacilitatorURL checks that the facilitator URL uses HTTPS.
// Payment proofs sent over plain HTTP could be intercepted.
// Loopback addresses (localhost, 127.0.0.1, [::1]) and k3d/Docker internal
// addresses are exempted for local development and testing.
func ValidateFacilitatorURL(u string) error {
	parsed, err := url.Parse(u)
	if err != nil {
		return fmt.Errorf("invalid facilitator URL %q: %w", u, err)
	}

	if parsed.Scheme == "https" {
		return nil
	}

	if parsed.Scheme != "http" {
		return fmt.Errorf("facilitator URL must use HTTPS (except localhost): %q", u)
	}

	// Allow loopback and container-internal hostnames for local dev/testing.
	host := parsed.Hostname()
	switch host {
	case "localhost", "127.0.0.1", "::1",
		"host.k3d.internal", "host.docker.internal":
		return nil
	}

	return fmt.Errorf("facilitator URL must use HTTPS (except localhost): %q", u)
}
