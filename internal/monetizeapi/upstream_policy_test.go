package monetizeapi

import (
	"strings"
	"testing"
)

func TestValidateUpstreamTarget(t *testing.T) {
	validHTTP := func() *ServiceOffer {
		o := &ServiceOffer{
			Spec: ServiceOfferSpec{
				Type: "http",
				Upstream: ServiceOfferUpstream{
					Service:    "api-server",
					Namespace:  "my-app",
					Port:       8080,
					HealthPath: "/health/readiness",
				},
			},
		}
		o.Name = "my-api"
		o.Namespace = "my-app"
		return o
	}

	if err := ValidateUpstreamTarget(validHTTP()); err != nil {
		t.Fatalf("expected valid offer to pass, got: %v", err)
	}

	t.Run("rejects cross-namespace upstream", func(t *testing.T) {
		o := validHTTP()
		o.Spec.Upstream.Namespace = "llm"
		err := ValidateUpstreamTarget(o)
		if err == nil || !strings.Contains(err.Error(), "must match ServiceOffer namespace") {
			t.Fatalf("expected cross-namespace rejection, got: %v", err)
		}
		if got := o.EffectiveNamespace(); got != "my-app" {
			t.Fatalf("EffectiveNamespace() = %q, want offer's own namespace my-app", got)
		}
	})

	t.Run("rejects protected platform and operator namespaces", func(t *testing.T) {
		for _, ns := range []string{"kube-system", "obol-frontend", "monitoring", "erpc", "traefik", "x402", "reloader", "hermes-obol-agent"} {
			o := validHTTP()
			o.Namespace = ns
			o.Spec.Upstream.Namespace = ns
			if err := ValidateUpstreamTarget(o); err == nil {
				t.Errorf("expected namespace %q to be rejected", ns)
			}
		}
	})

	t.Run("rejects protected services and ports", func(t *testing.T) {
		cases := []struct {
			svc  string
			port int64
		}{
			{"remote-signer", 8080},
			{"my-remote-signer", 8080},
			{"x402-buyer", 8402},
			{"dv-pod-charon", 8080},
			{"api-server", 9000},
			{"api-server", 8551},
			{"api-server", 3600},
			{"api-server", 6443},
			{"signer", 8080},
			{"lido-validator-ejector", 8080},
			{"my-web3signer", 8080},
			{"web3signer-0", 8080},
			{"teku-validators", 8080},
			{"remote-signers", 8080},
		}
		for _, tc := range cases {
			o := validHTTP()
			o.Spec.Upstream.Service = tc.svc
			o.Spec.Upstream.Port = tc.port
			if err := ValidateUpstreamTarget(o); err == nil {
				t.Errorf("expected %s:%d to be rejected", tc.svc, tc.port)
			}
		}
	})

	t.Run("name tokens match whole hyphen-separated words only", func(t *testing.T) {
		for _, svc := range []string{"designer-api", "schema-validation", "cosigner2", "charonette"} {
			o := validHTTP()
			o.Spec.Upstream.Service = svc
			o.Spec.Upstream.Port = 8080
			if err := ValidateUpstreamTarget(o); err != nil {
				t.Errorf("%s:8080 rejected: %v", svc, err)
			}
		}
	})

	t.Run("allows litellm and ollama in llm namespace", func(t *testing.T) {
		for _, tc := range []struct {
			svc  string
			port int64
			hp   string
		}{
			{"litellm", 4000, "/health/readiness"},
			{"ollama", 11434, "/api/tags"},
		} {
			o := &ServiceOffer{
				Spec: ServiceOfferSpec{
					Type: "http",
					Upstream: ServiceOfferUpstream{
						Service:    tc.svc,
						Namespace:  "llm",
						Port:       tc.port,
						HealthPath: tc.hp,
					},
				},
			}
			o.Name = "llm-offer"
			o.Namespace = "llm"
			if err := ValidateUpstreamTarget(o); err != nil {
				t.Errorf("expected %s:%d in llm to be allowed, got: %v", tc.svc, tc.port, err)
			}
		}
	})

	t.Run("rejects SSRF and traversal healthPaths", func(t *testing.T) {
		badPaths := []string{
			"@169.254.169.254/latest/meta-data/",
			"http://169.254.169.254/",
			"//evil.example.com/health",
			"health",
			"/health/../admin",
			"/health//check",
			"/health\r\nX-Injected: 1",
			"/user@host/health",
		}
		for _, hp := range badPaths {
			if err := ValidateHealthPath(hp); err == nil {
				t.Errorf("expected healthPath %q to be rejected", hp)
			}
		}
	})
}
