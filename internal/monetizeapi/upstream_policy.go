package monetizeapi

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
)

var (
	dns1123LabelRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`)
	healthPathRe   = regexp.MustCompile(`^/[A-Za-z0-9/_.-]*$`)
)

// forbiddenSellNamespaces are platform and control-plane namespaces whose
// workloads must never be exposed onto the public tunnel via a ServiceOffer.
var forbiddenSellNamespaces = map[string]string{
	"kube-system":     "Kubernetes control-plane namespace",
	"kube-public":     "Kubernetes system namespace",
	"kube-node-lease": "Kubernetes system namespace",
	"traefik":         "ingress and tunnel control-plane namespace",
	"x402":            "x402 payment gateway and controller namespace",
	"obol-frontend":   "local-only operator dashboard namespace",
	"monitoring":      "local-only Prometheus and Grafana namespace",
	"erpc":            "eRPC gateway namespace (expose RPC explicitly if intended, never raw internal service)",
	"reloader":        "cluster secret reloader namespace",
}

// forbiddenSellServices are Service names that hold signing keys, pre-signed
// payment pools, or internal control-plane APIs and must never be proxied.
var forbiddenSellServices = map[string]string{
	"kubernetes":       "Kubernetes API server",
	"kube-dns":         "cluster DNS",
	"remote-signer":    "wallet remote-signer API",
	"web3signer":       "validator/wallet remote signer",
	"x402-buyer":       "buy-side pre-signed payment pool",
	"x402-verifier":    "x402 payment verifier internal service",
	"job-broker":       "x402 async job broker internal service",
	"obol-frontend":    "local-only operator dashboard",
	"charon":           "distributed validator middleware",
	"charon-cluster":   "distributed validator cluster",
	"charon-relay":     "distributed validator relay",
	"dv-pod":           "distributed validator pod",
	"ethereum-beacon":  "consensus beacon node internal API",
	"ethereum-metrics": "node metrics service",
}

// forbiddenSellNameTokens match Service names of validator/signer workloads
// regardless of release prefix/suffix (e.g. my-app-remote-signer). They match
// whole hyphen-separated tokens (plural forms listed too), so "designer-api"
// or "schema-validation" are not caught by "signer" / "validator".
var forbiddenSellNameTokens = []string{
	"validator",
	"validators",
	"signer",
	"signers",
	"web3signer",
	"keystore",
	"keystores",
	"charon",
	"dv-pod",
	"x402-buyer",
}

// forbiddenSellPorts are well-known ports of validator, signer, control-plane,
// and node-internal APIs that must never be published behind a ServiceOffer.
var forbiddenSellPorts = map[int64]string{
	3600:  "charon validator API",
	3610:  "charon p2p",
	3620:  "charon monitoring",
	3630:  "charon reserved port",
	3640:  "charon relay HTTP",
	5051:  "validator client / beacon API",
	5052:  "beacon node API",
	5054:  "beacon node metrics",
	5062:  "validator client HTTP API",
	6443:  "Kubernetes API server",
	7500:  "validator client API",
	8545:  "execution JSON-RPC",
	8546:  "execution JSON-RPC websocket",
	8551:  "execution engine API",
	9000:  "remote-signer / consensus p2p",
	9001:  "consensus p2p",
	10250: "kubelet API",
	30303: "execution p2p",
}

// IsForbiddenSellNamespace reports whether a namespace is a protected platform
// or operator-agent namespace that may never host or back a ServiceOffer.
func IsForbiddenSellNamespace(ns string) (bool, string) {
	lower := strings.ToLower(strings.TrimSpace(ns))
	if why, blocked := forbiddenSellNamespaces[lower]; blocked {
		return true, why
	}
	if strings.HasPrefix(lower, "hermes-") {
		return true, "operator Hermes namespace (sell isolated sub-agents in agent-* via obol agent new + obol sell agent)"
	}
	return false, ""
}

// IsForbiddenSellService reports whether an upstream Service name or port
// targets a protected internal workload (signer, validator, buyer pool, etc.).
func IsForbiddenSellService(service string, port int64) (bool, string) {
	lower := strings.ToLower(strings.TrimSpace(service))
	if why, blocked := forbiddenSellServices[lower]; blocked {
		return true, why
	}
	bounded := "-" + lower + "-"
	for _, tok := range forbiddenSellNameTokens {
		if strings.Contains(bounded, "-"+tok+"-") {
			return true, fmt.Sprintf("protected %s service", tok)
		}
	}
	if why, blocked := forbiddenSellPorts[port]; blocked {
		// Port numbers are a blunt signal: plenty of ordinary apps use 9000
		// or 8545. Say so, so the operator knows to move the Service port.
		return true, fmt.Sprintf("port %d is reserved for %s; if this is an ordinary app, expose it on a different Service port", port, why)
	}
	return false, ""
}

// ValidateHealthPath ensures an upstream health probe path is a clean,
// origin-relative HTTP path starting with "/" so URL construction can never
// suffer authority/userinfo confusion ("@host") or path traversal ("..").
func ValidateHealthPath(hp string) error {
	if hp == "" {
		return nil
	}
	if len(hp) > 256 {
		return errors.New("healthPath exceeds 256 characters")
	}
	if !strings.HasPrefix(hp, "/") || strings.HasPrefix(hp, "//") {
		return fmt.Errorf("healthPath %q must start with a single '/'", hp)
	}
	if !healthPathRe.MatchString(hp) {
		return fmt.Errorf("healthPath %q contains invalid URL characters", hp)
	}
	pathPart, _, _ := strings.Cut(hp, "?")
	for seg := range strings.SplitSeq(pathPart, "/") {
		if seg == "." || seg == ".." {
			return fmt.Errorf("healthPath %q must not contain dot segments", hp)
		}
	}
	cleaned := path.Clean(pathPart)
	if pathPart != "/" && strings.HasSuffix(pathPart, "/") {
		cleaned += "/"
	}
	if cleaned != pathPart {
		return fmt.Errorf("healthPath %q must be canonical (got %q)", hp, cleaned)
	}
	return nil
}

// ValidateHTTPUpstream validates an HTTP ServiceOffer upstream tuple without
// requiring callers to construct a full Kubernetes ObjectMeta.
func ValidateHTTPUpstream(namespace, service string, port int64, healthPath string) error {
	offer := &ServiceOffer{
		Spec: ServiceOfferSpec{
			Type: "http",
			Upstream: ServiceOfferUpstream{
				Service:    service,
				Namespace:  namespace,
				Port:       port,
				HealthPath: healthPath,
			},
		},
	}
	offer.Namespace = namespace
	return ValidateUpstreamTarget(offer)
}

// ValidateUpstreamTarget enforces same-namespace isolation, protected
// namespace/service/port denylists, DNS-1123 naming, and healthPath safety for
// a ServiceOffer before either the controller probes it or x402-verifier
// proxies public traffic to it.
func ValidateUpstreamTarget(offer *ServiceOffer) error {
	if offer == nil {
		return errors.New("nil ServiceOffer")
	}

	if offer.Namespace != "" {
		if !dns1123LabelRe.MatchString(offer.Namespace) {
			return fmt.Errorf("offer namespace %q is not a valid DNS-1123 label", offer.Namespace)
		}
		if blocked, why := IsForbiddenSellNamespace(offer.Namespace); blocked {
			return fmt.Errorf("namespace %q cannot publish ServiceOffers: %s", offer.Namespace, why)
		}
	}

	if offer.IsAgent() {
		if refNs := strings.TrimSpace(offer.Spec.Agent.Ref.Namespace); refNs != "" {
			if blocked, why := IsForbiddenSellNamespace(refNs); blocked {
				return fmt.Errorf("agent ref namespace %q is forbidden: %s", refNs, why)
			}
		}
		return nil
	}

	up := offer.Spec.Upstream
	if up.Namespace != "" {
		if !dns1123LabelRe.MatchString(up.Namespace) {
			return fmt.Errorf("upstream.namespace %q is not a valid DNS-1123 label", up.Namespace)
		}
		if offer.Namespace != "" && up.Namespace != offer.Namespace {
			return fmt.Errorf("upstream.namespace %q must match ServiceOffer namespace %q", up.Namespace, offer.Namespace)
		}
		if blocked, why := IsForbiddenSellNamespace(up.Namespace); blocked {
			return fmt.Errorf("upstream.namespace %q is forbidden: %s", up.Namespace, why)
		}
	}

	svc := strings.TrimSpace(up.Service)
	if svc == "" {
		return errors.New("upstream.service is required")
	}
	if !dns1123LabelRe.MatchString(svc) {
		return fmt.Errorf("upstream.service %q is not a valid DNS-1123 label", up.Service)
	}

	port := offer.EffectivePort()
	if port < 1 || port > 65535 {
		return fmt.Errorf("upstream.port %d out of range 1..65535", port)
	}
	if blocked, why := IsForbiddenSellService(svc, port); blocked {
		return fmt.Errorf("upstream %s:%d cannot be exposed via ServiceOffer: %s", svc, port, why)
	}

	if err := ValidateHealthPath(up.HealthPath); err != nil {
		return err
	}

	return nil
}
