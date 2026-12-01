package x402

import (
	"context"
	"encoding/base64"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/monetizeapi"
	"github.com/ObolNetwork/obol-stack/internal/schemas"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

// WatchServiceOffers runs the ServiceOffer + upstream-auth Secret informers and
// pushes rendered RouteRules to apply on every change. The optional
// onFirstApply callback is invoked exactly once after the post-cache-sync
// refresh succeeds; it is the signal that the route source has produced its
// first usable snapshot. Pass nil to skip.
func WatchServiceOffers(ctx context.Context, cfg *rest.Config, apply func([]RouteRule) error, onFirstApply func()) error {
	client, err := dynamic.NewForConfig(cfg)
	if err != nil {
		return fmt.Errorf("create dynamic client: %w", err)
	}

	offerFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, nil)
	litellmSecretFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, func(options *metav1.ListOptions) {
		options.FieldSelector = fields.OneTermEqualSelector("metadata.name", "litellm-secrets").String()
	})
	hermesSecretFactory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(client, 0, metav1.NamespaceAll, func(options *metav1.ListOptions) {
		options.FieldSelector = fields.OneTermEqualSelector("metadata.name", "hermes-api-server").String()
	})
	offers := offerFactory.ForResource(monetizeapi.ServiceOfferGVR).Informer()
	litellmSecrets := litellmSecretFactory.ForResource(monetizeapi.SecretGVR).Informer()
	hermesSecrets := hermesSecretFactory.ForResource(monetizeapi.SecretGVR).Informer()

	refresh := func() (ok bool) {
		secretItems := append([]any{}, litellmSecrets.GetStore().List()...)
		secretItems = append(secretItems, hermesSecrets.GetStore().List()...)
		routes, err := routesFromStore(offers.GetStore().List(), secretItems)
		if err != nil {
			log.Printf("x402-serviceoffer-source: render routes: %v", err)
			return false
		}
		if err := apply(routes); err != nil {
			log.Printf("x402-serviceoffer-source: apply routes: %v", err)
			return false
		}
		log.Printf("x402-serviceoffer-source: routes reloaded (%d routes)", len(routes))
		return true
	}

	handler := cache.ResourceEventHandlerFuncs{
		AddFunc:    func(any) { refresh() },
		UpdateFunc: func(_, _ any) { refresh() },
		DeleteFunc: func(any) { refresh() },
	}
	offers.AddEventHandler(handler)
	litellmSecrets.AddEventHandler(handler)
	hermesSecrets.AddEventHandler(handler)

	go offers.Run(ctx.Done())
	go litellmSecrets.Run(ctx.Done())
	go hermesSecrets.Run(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), offers.HasSynced, litellmSecrets.HasSynced, hermesSecrets.HasSynced) {
		return fmt.Errorf("wait for serviceoffer informer sync")
	}

	if refresh() && onFirstApply != nil {
		onFirstApply()
	}
	<-ctx.Done()
	return nil
}

func routesFromStore(offerItems, secretItems []any) ([]RouteRule, error) {
	litellmAuthByNamespace, hermesAuthByNamespace, err := upstreamAuthByNamespace(secretItems)
	if err != nil {
		return nil, err
	}

	routes := make([]RouteRule, 0, len(offerItems))
	for _, item := range offerItems {
		obj, ok := item.(*unstructured.Unstructured)
		if !ok {
			continue
		}

		var offer monetizeapi.ServiceOffer
		if err := runtime.DefaultUnstructuredConverter.FromUnstructured(obj.Object, &offer); err != nil {
			return nil, err
		}
		if offer.Spec.Upstream.Namespace == "" {
			offer.Spec.Upstream.Namespace = offer.Namespace
		}
		// Draining offers keep their route up until the grace period
		// expires so in-flight payments can settle. Only skip after the
		// drain window has elapsed — at that point the controller has
		// also torn down the HTTPRoute, so the verifier rule would
		// gate traffic against a non-existent backend.
		if offer.DrainExpired(time.Now()) || !offerConditionTrue(offer.Status, "RoutePublished") {
			continue
		}
		if err := monetizeapi.ValidateUpstreamTarget(&offer); err != nil {
			log.Printf("x402: skipping ServiceOffer %s/%s with forbidden upstream: %v", offer.Namespace, offer.Name, err)
			continue
		}

		upstreamAuth := litellmAuthByNamespace[offer.EffectiveNamespace()]
		if offer.IsAgent() {
			upstreamAuth = hermesAuthByNamespace[offer.Spec.Agent.Ref.Namespace]
		}
		rules, err := routeRulesFromOffer(&offer, upstreamAuth)
		if err != nil {
			log.Printf("x402: skipping invalid ServiceOffer %s/%s: %v", offer.Namespace, offer.Name, err)
			continue
		}
		routes = append(routes, rules...)
	}

	// Most-specific-first so matchRoute's first-match-wins resolves
	// overlaps correctly: an offer's free /healthz beats its own paid
	// catch-all, and a nested offer's prefix beats an enclosing one.
	sortRoutesBySpecificity(routes)

	return routes, nil
}

// RouteRulesForOffer exposes the ServiceOffer→RouteRule rendering for
// cross-package consistency tests: the discovery surfaces
// (openapi/skill.md/services.json in internal/serviceoffercontroller) must
// enumerate exactly the routes this package gates, at the same prices.
// Not used on any production path outside this package.
func RouteRulesForOffer(offer *monetizeapi.ServiceOffer, upstreamAuth string) ([]RouteRule, error) {
	return routeRulesFromOffer(offer, upstreamAuth)
}

// routeRulesFromOffer renders one RouteRule per entry in the offer's route
// table (spec.routes, or the synthesized paid catch-all for offers without
// one). Every rule shares the offer's upstream wiring; per-route variation
// is the pattern, the gate class, an optional price override, and the
// discovery summary.
func routeRulesFromOffer(offer *monetizeapi.ServiceOffer, upstreamAuth string) ([]RouteRule, error) {
	base, err := routeRuleFromOffer(offer, upstreamAuth)
	if err != nil {
		return nil, err
	}

	async := offer.Spec.Async.Enabled
	specRoutes := offer.EffectiveRoutes()
	rules := make([]RouteRule, 0, len(specRoutes)+1)
	for _, rt := range specRoutes {
		rule := base
		rule.Pattern = joinRoutePattern(offer.EffectivePath(), rt.Path)
		rule.Methods = append([]string(nil), rt.Methods...)
		rule.Gate = rt.EffectiveGate()
		rule.FreeQuota = rt.FreeQuota
		if rt.Summary != "" {
			rule.Description = rt.Summary
		}
		if async && rt.EffectiveGate() == monetizeapi.GatePaid {
			rule.Async = true
			rule.BrokerURL = brokerBaseURL()
			rule.AsyncTTL = offer.Spec.Async.EffectiveTTL().String()
			rule.AsyncVisibility = offer.Spec.Async.EffectiveResultVisibility()
		}

		switch {
		case rule.IsFree(), rule.IsAuth():
			// Free and auth carve-outs: no payment surface at all (auth
			// substitutes a SIWX credential for payment). Upstream wiring
			// (UpstreamURL/StripPrefix/UpstreamAuth) stays so HandleProxy
			// can serve them.
			rule.Price = "0"
			rule.Payments = nil
		case rt.HasPriceOverride():
			// Per-route price replaces the primary payment option's price
			// and the route becomes single-payment (documented CRD
			// semantics: multi-currency overrides are unsupported).
			p := offer.EffectivePayments()[0]
			p.Price = rt.Price
			rp, err := routePaymentFromSpec(p)
			if err != nil {
				return nil, fmt.Errorf("route %s price override: %w", rt.Path, err)
			}
			rule.Price = rp.Price
			rule.PriceModel = rp.PriceModel
			rule.PerMTok = rp.PerMTok
			rule.ApproxTokensPerRequest = rp.ApproxTokensPerRequest
			rule.Payments = []RoutePayment{rp}
		}

		rules = append(rules, rule)
	}

	// Async offers auto-publish <offer>/jobs/* — free status pages, gated
	// results, wallet-scoped listing — all served by the broker (which
	// tells job lookups from submits by path). No routes[] entry needed;
	// declaring one anyway is a path conflict the specificity sort resolves
	// in the declared route's favor.
	if async {
		jobs := base
		jobs.Pattern = joinRoutePattern(offer.EffectivePath(), "/jobs/*")
		jobs.Gate = "free"
		jobs.Price = "0"
		jobs.Payments = nil
		jobs.UpstreamPaths = nil // served by the broker, never the upstream
		jobs.BodyPolicy = ""
		jobs.Async = true
		jobs.BrokerURL = brokerBaseURL()
		jobs.Description = "Async job status, results, and wallet-scoped listing"
		rules = append(rules, jobs)
	}

	return rules, nil
}

// brokerBaseURL is the in-cluster job broker; JOB_BROKER_URL overrides for
// tests and out-of-cluster runs.
func brokerBaseURL() string {
	if v := os.Getenv("JOB_BROKER_URL"); v != "" {
		return v
	}
	return "http://job-broker.x402.svc.cluster.local:8090"
}

// joinRoutePattern anchors a route-table path (relative to the offer's
// public prefix) into a verifier match pattern. "/" means the offer root
// itself (exact).
func joinRoutePattern(offerPath, routePath string) string {
	base := strings.TrimSuffix(offerPath, "/")
	if routePath == "" || routePath == "/" {
		return base
	}
	return base + routePath
}

func routeRuleFromOffer(offer *monetizeapi.ServiceOffer, upstreamAuth string) (RouteRule, error) {
	if err := monetizeapi.ValidateUpstreamTarget(offer); err != nil {
		return RouteRule{}, err
	}

	// Build one RoutePayment per accepted payment option. EffectivePayments
	// returns the multi-payment list when present, else a one-element slice
	// from spec.payment — so single- and multi-payment offers share this path.
	payments := offer.EffectivePayments()
	routePayments := make([]RoutePayment, 0, len(payments))
	for i := range payments {
		rp, err := routePaymentFromSpec(payments[i])
		if err != nil {
			return RouteRule{}, err
		}
		routePayments = append(routePayments, rp)
	}
	// The primary option (payments[0]) populates the inline fields so the
	// HTML 402 page, metrics defaults, and any direct rule.PayTo/Network
	// readers keep working unchanged for single-payment offers.
	primary := routePayments[0]

	// Agent-type offers derive their upstream URL from the controller's
	// resolved view (ServiceOffer.status.agentResolution), which the
	// reconciler populates after looking up the referenced Agent CR. Never
	// fall through to spec.upstream when agentResolution is absent.
	upstreamURL := ""
	if offer.IsAgent() {
		if offer.Status.AgentResolution == nil || offer.Status.AgentResolution.Endpoint == "" {
			return RouteRule{}, fmt.Errorf("agent offer %s/%s has no resolved endpoint", offer.Namespace, offer.Name)
		}
		upstreamURL = offer.Status.AgentResolution.Endpoint
	} else {
		upstreamURL = fmt.Sprintf("http://%s.%s.svc.cluster.local:%d",
			offer.Spec.Upstream.Service,
			offer.EffectiveNamespace(),
			offer.EffectivePort(),
		)
	}
	stripPrefix := offer.EffectivePath()

	rule := RouteRule{
		Pattern:                strings.TrimSuffix(offer.EffectivePath(), "/") + "/*",
		Hostname:               offer.Spec.Hostname,
		Price:                  primary.Price,
		Description:            offer.Spec.Registration.Description,
		OfferType:              offer.Spec.Type,
		PayTo:                  primary.PayTo,
		Network:                primary.Network,
		AssetAddress:           primary.AssetAddress,
		AssetSymbol:            primary.AssetSymbol,
		AssetDecimals:          primary.AssetDecimals,
		AssetTransferMethod:    primary.AssetTransferMethod,
		EIP712Name:             primary.EIP712Name,
		EIP712Version:          primary.EIP712Version,
		UpstreamAuth:           effectiveUpstreamAuth(offer, upstreamAuth),
		UpstreamPaths:          upstreamPathsForOffer(offer),
		BodyPolicy:             bodyPolicyForOffer(offer),
		UpstreamURL:            upstreamURL,
		StripPrefix:            stripPrefix,
		PriceModel:             primary.PriceModel,
		PerMTok:                primary.PerMTok,
		ApproxTokensPerRequest: primary.ApproxTokensPerRequest,
		OfferNamespace:         offer.Namespace,
		OfferName:              offer.Name,
		MaxTimeoutSeconds:      primary.MaxTimeoutSeconds,
		Payments:               routePayments,
	}

	if offer.Spec.Branding != nil {
		patch := offer.Spec.Branding.ProfilePatch()
		rule.Branding = &patch
	}

	if offer.IsAgent() && offer.Status.AgentResolution != nil {
		res := offer.Status.AgentResolution
		rule.AgentModel = res.Model
		rule.AgentSkills = append([]string(nil), res.Skills...)
		rule.AgentRuntime = res.Runtime
		rule.Model = res.Model
	} else {
		rule.Model = strings.TrimSpace(offer.Spec.Model.Name)
	}

	return rule, nil
}

// routePaymentFromSpec converts a single ServiceOffer payment option into a
// RoutePayment, resolving the enforced request price from whichever price
// slot is set (and approximating perMTok into a per-request charge for the
// phase-1 request-based gate). Network is normalized to CAIP-2 so the
// verifier's chain lookup resolves it.
func routePaymentFromSpec(p monetizeapi.ServiceOfferPayment) (RoutePayment, error) {
	price, priceModel, perMTok, approx, err := effectivePriceForOption(p)
	if err != nil {
		return RoutePayment{}, err
	}
	return RoutePayment{
		Price:                  price,
		PayTo:                  p.PayTo,
		Network:                NormalizeNetworkID(p.Network),
		AssetAddress:           p.Asset.Address,
		AssetSymbol:            p.Asset.Symbol,
		AssetDecimals:          int(p.Asset.Decimals),
		AssetTransferMethod:    p.Asset.TransferMethod,
		EIP712Name:             p.Asset.EIP712Name,
		EIP712Version:          p.Asset.EIP712Version,
		PriceModel:             priceModel,
		PerMTok:                perMTok,
		ApproxTokensPerRequest: approx,
		MaxTimeoutSeconds:      p.MaxTimeoutSeconds,
	}, nil
}

func effectivePriceForOption(p monetizeapi.ServiceOfferPayment) (price, priceModel, perMTok string, approx int, err error) {
	switch {
	case p.Price.PerRequest != "":
		return p.Price.PerRequest, "perRequest", "", 0, nil
	case p.Price.PerMTok != "":
		price, err := schemas.ApproximateRequestPriceFromPerMTok(p.Price.PerMTok)
		if err != nil {
			return "", "", "", 0, fmt.Errorf("invalid perMTok price %q: %w", p.Price.PerMTok, err)
		}
		return price, "perMTok", p.Price.PerMTok, schemas.ApproxTokensPerRequest, nil
	case p.Price.PerHour != "":
		return p.Price.PerHour, "perHour", "", 0, nil
	default:
		return "0", "", "", 0, nil
	}
}

func upstreamAuthByNamespace(items []any) (map[string]string, map[string]string, error) {
	litellmAuth := make(map[string]string)
	hermesAuth := make(map[string]string)
	for _, item := range items {
		obj, ok := item.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		dataKey := ""
		switch obj.GetName() {
		case "litellm-secrets":
			dataKey = "LITELLM_MASTER_KEY"
		case "hermes-api-server":
			dataKey = "API_SERVER_KEY"
		default:
			continue
		}

		value, found, err := unstructured.NestedString(obj.Object, "data", dataKey)
		if err != nil {
			return nil, nil, err
		}
		if !found || value == "" {
			continue
		}

		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			return nil, nil, err
		}
		token := strings.TrimSpace(string(decoded))
		if token == "" {
			continue
		}
		switch obj.GetName() {
		case "litellm-secrets":
			litellmAuth[obj.GetNamespace()] = "Bearer " + token
		case "hermes-api-server":
			hermesAuth[obj.GetNamespace()] = "Bearer " + token
		}
	}
	return litellmAuth, hermesAuth, nil
}

func effectiveUpstreamAuth(offer *monetizeapi.ServiceOffer, upstreamAuth string) string {
	if offer.IsAgent() {
		return upstreamAuth
	}
	if !strings.EqualFold(offer.Spec.Upstream.Service, "litellm") {
		return ""
	}
	return upstreamAuth
}

func offerConditionTrue(status monetizeapi.ServiceOfferStatus, conditionType string) bool {
	for _, condition := range status.Conditions {
		if condition.Type == conditionType {
			return condition.Status == "True"
		}
	}
	return false
}
