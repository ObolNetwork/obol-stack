package defaults

import (
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/images"
	"github.com/ObolNetwork/obol-stack/internal/version"
)

func TestRefreshInfrastructure_DevModeRewritesManagedImages(t *testing.T) {
	t.Setenv("OBOL_DEVELOPMENT", "true")

	cfg := &config.Config{ConfigDir: t.TempDir()}
	if _, err := RefreshInfrastructure(cfg, backendK3s, "test-stack", RefreshOptions{Force: true, Reset: true}); err != nil {
		t.Fatalf("RefreshInfrastructure: %v", err)
	}

	x402Path := filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "x402.yaml")
	data, err := os.ReadFile(x402Path)
	if err != nil {
		t.Fatalf("read x402.yaml: %v", err)
	}
	out := string(data)
	devTag := DevImageTag()

	for _, base := range []string{
		"ghcr.io/obolnetwork/x402-verifier",
		"ghcr.io/obolnetwork/serviceoffer-controller",
		"ghcr.io/obolnetwork/job-broker",
	} {
		want := base + ":" + devTag
		if !strings.Contains(out, want) {
			t.Errorf("dev mode did not rewrite to %q in %s", want, x402Path)
		}
		if strings.Contains(out, base+"@sha256:") {
			t.Errorf("dev mode left digest pin on %s", base)
		}
		if strings.Contains(out, base+":"+images.PlaceholderTag) {
			t.Errorf("dev mode left placeholder on %s", base)
		}
		if strings.Contains(out, base+":latest") {
			t.Errorf("dev mode left :latest on %s", base)
		}
	}

	if got := ReadDevImageTag(cfg); got != devTag {
		t.Errorf("persisted dev image tag = %q, want %q", got, devTag)
	}

	llmPath := filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "llm.yaml")
	llmData, err := os.ReadFile(llmPath)
	if err != nil {
		t.Fatalf("read llm.yaml: %v", err)
	}
	buyer := "ghcr.io/obolnetwork/x402-buyer"
	if !strings.Contains(string(llmData), buyer+":"+devTag) {
		t.Errorf("dev mode did not rewrite x402-buyer to :%s", devTag)
	}
	if strings.Contains(string(llmData), buyer+":"+devTag+"@sha256:") {
		t.Errorf("dev mode left orphan @sha256 on x402-buyer")
	}

	// The front-end pin lives in a helmfile .yaml.gotmpl values file; dev
	// mode must point it at the locally-built web/frontend image too.
	frontendPath := filepath.Join(cfg.ConfigDir, "defaults", "values", "obol-frontend.yaml.gotmpl")
	frontendData, err := os.ReadFile(frontendPath)
	if err != nil {
		t.Fatalf("read obol-frontend values: %v", err)
	}
	frontend := "ghcr.io/obolnetwork/obol-stack-front-end"
	if !strings.Contains(string(frontendData), frontend+":"+devTag) {
		t.Errorf("dev mode did not rewrite %s to :%s", frontend, devTag)
	}
	if strings.Contains(string(frontendData), images.PlaceholderTag) {
		t.Errorf("dev mode left placeholder in %s", frontendPath)
	}
}

func TestDevImageTag_Format(t *testing.T) {
	tag := DevImageTag()
	if tag == "latest" {
		t.Skip("not a git checkout")
	}
	if !regexp.MustCompile(`^dev-[0-9a-f]{7,40}$`).MatchString(tag) {
		t.Errorf("DevImageTag() = %q, want dev-<short-sha> or latest", tag)
	}
}

func TestReadDevImageTag_FallbackWhenAbsent(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	if got := ReadDevImageTag(cfg); got != "latest" {
		t.Errorf("ReadDevImageTag with no file = %q, want latest", got)
	}
}

// ResolveWorkloadImage must hand dynamically-created workloads (storefront,
// demo-server) the locally-imported dev tag under OBOL_DEVELOPMENT. Using
// images.Resolve there returns :latest, which imagePullPolicy IfNotPresent
// satisfies from a stale registry pull instead of the `stack up` local build
// (the tunnel-storefront crashloop).
func TestResolveWorkloadImage_DevUsesRecordedTag(t *testing.T) {
	t.Setenv("OBOL_DEVELOPMENT", "true")

	cfg := &config.Config{ConfigDir: t.TempDir()}
	tagFile := filepath.Join(cfg.ConfigDir, devImageTagFile)
	if err := os.WriteFile(tagFile, []byte("dev-cafe0123beef\n"), 0o600); err != nil {
		t.Fatalf("write dev image tag: %v", err)
	}

	got := ResolveWorkloadImage(cfg, "ghcr.io/obolnetwork/demo-server")
	want := "ghcr.io/obolnetwork/demo-server:dev-cafe0123beef"
	if got != want {
		t.Errorf("ResolveWorkloadImage dev = %q, want %q", got, want)
	}

	// No recorded tag → fall back to :latest (same as before the fix).
	if got := ResolveWorkloadImage(&config.Config{ConfigDir: t.TempDir()}, "ghcr.io/obolnetwork/demo-server"); got != "ghcr.io/obolnetwork/demo-server:latest" {
		t.Errorf("ResolveWorkloadImage dev without tag file = %q, want :latest", got)
	}
}

func TestResolveWorkloadImage_ProductionDelegatesToResolve(t *testing.T) {
	t.Setenv("OBOL_DEVELOPMENT", "")
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")

	cfg := &config.Config{ConfigDir: t.TempDir()}
	got := ResolveWorkloadImage(cfg, "ghcr.io/obolnetwork/demo-server")
	if got != images.Resolve("ghcr.io/obolnetwork/demo-server") {
		t.Errorf("ResolveWorkloadImage prod = %q, want images.Resolve result", got)
	}
}

func TestRefreshInfrastructure_ProductionUsesCommitSHA(t *testing.T) {
	// Production path: rewrite placeholder → :GitCommit (digest skipped for
	// offline unit tests). Never :latest, never leave the placeholder.
	t.Setenv("OBOL_DEVELOPMENT", "")
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")
	prev := version.GitCommit
	version.GitCommit = "abc1234"
	t.Cleanup(func() { version.GitCommit = prev })

	cfg := &config.Config{ConfigDir: t.TempDir()}
	if _, err := RefreshInfrastructure(cfg, backendK3s, "test-stack", RefreshOptions{Force: true, Reset: true}); err != nil {
		t.Fatalf("RefreshInfrastructure: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "x402.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := string(data)
	for _, base := range []string{
		"ghcr.io/obolnetwork/x402-verifier",
		"ghcr.io/obolnetwork/serviceoffer-controller",
		"ghcr.io/obolnetwork/job-broker",
	} {
		want := base + ":abc1234"
		if !strings.Contains(out, want) {
			t.Errorf("production missing %s", want)
		}
		if strings.Contains(out, base+":latest") {
			t.Errorf("production downgraded %s to :latest", base)
		}
		if strings.Contains(out, base+":"+images.PlaceholderTag) {
			t.Errorf("production left placeholder on %s", base)
		}
	}
}

func TestRefreshInfrastructureRendersStackPlaceholders(t *testing.T) {
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")
	cfg := &config.Config{ConfigDir: t.TempDir()}

	if _, err := RefreshInfrastructure(cfg, backendK3s, "test-stack", RefreshOptions{Force: true, Reset: true}); err != nil {
		t.Fatalf("RefreshInfrastructure: %v", err)
	}

	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "llm.yaml"))
	if err != nil {
		t.Fatalf("read llm defaults: %v", err)
	}

	out := string(data)

	// The ollama Endpoints IP must be rendered and routable — never loopback,
	// which Kubernetes rejects in Endpoints (enforced since v1.33).
	endpointIP := regexp.MustCompile(`ip: "([^"]+)"`).FindStringSubmatch(out)
	if endpointIP == nil {
		t.Fatalf("rendered defaults contain no ollama endpoint IP:\n%s", out)
	}

	if parsed := net.ParseIP(endpointIP[1]); parsed == nil || parsed.IsLoopback() {
		t.Fatalf("ollama endpoint rendered as %q, want a routable non-loopback IP", endpointIP[1])
	}

	for _, want := range []string{
		`LITELLM_MASTER_KEY: "sk-obol-test-stack"`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("rendered defaults missing %q:\n%s", want, out)
		}
	}
	for _, unexpected := range []string{"{{OLLAMA_HOST_IP}}", "{{CLUSTER_ID}}", "{{LITELLM_MASTER_KEY}}"} {
		if strings.Contains(out, unexpected) {
			t.Fatalf("rendered defaults still contain %q:\n%s", unexpected, out)
		}
	}
}

func TestEnsureLiteLLMMasterKey_RandomAndPreferredOverStackID(t *testing.T) {
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")
	cfg := &config.Config{ConfigDir: t.TempDir()}

	key1, err := EnsureLiteLLMMasterKey(cfg)
	if err != nil {
		t.Fatalf("EnsureLiteLLMMasterKey: %v", err)
	}
	if !strings.HasPrefix(key1, "sk-obol-") || len(key1) != len("sk-obol-")+64 {
		t.Fatalf("unexpected master key format %q (len=%d)", key1, len(key1))
	}
	key2, err := EnsureLiteLLMMasterKey(cfg)
	if err != nil {
		t.Fatalf("second EnsureLiteLLMMasterKey: %v", err)
	}
	if key2 != key1 {
		t.Fatalf("EnsureLiteLLMMasterKey must preserve existing key; got %q vs %q", key2, key1)
	}

	if _, err := RefreshInfrastructureIfChanged(cfg, backendK3s, "pet-name"); err != nil {
		t.Fatalf("RefreshInfrastructureIfChanged: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "llm.yaml"))
	if err != nil {
		t.Fatalf("read llm.yaml: %v", err)
	}
	if !strings.Contains(string(data), `LITELLM_MASTER_KEY: "`+key1+`"`) {
		t.Fatalf("llm.yaml did not render persisted random master key:\n%s", string(data))
	}
	if strings.Contains(string(data), "sk-obol-pet-name") {
		t.Fatalf("llm.yaml leaked petname-derived master key when .litellm-master-key exists")
	}
}

func TestRefreshInfrastructureIfChangedUsesStamp(t *testing.T) {
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")
	cfg := &config.Config{ConfigDir: t.TempDir()}

	refreshed, err := RefreshInfrastructureIfChanged(cfg, backendK3s, "test-stack")
	if err != nil {
		t.Fatalf("first RefreshInfrastructureIfChanged: %v", err)
	}
	if !refreshed {
		t.Fatal("first refresh should copy defaults")
	}

	marker := filepath.Join(cfg.ConfigDir, "defaults", "marker.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0o600); err != nil {
		t.Fatalf("write marker: %v", err)
	}

	refreshed, err = RefreshInfrastructureIfChanged(cfg, backendK3s, "test-stack")
	if err != nil {
		t.Fatalf("second RefreshInfrastructureIfChanged: %v", err)
	}
	if refreshed {
		t.Fatal("second refresh should be skipped for the same stamp")
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("unchanged refresh should not rewrite defaults tree: %v", err)
	}

	refreshed, err = RefreshInfrastructureIfChanged(cfg, backendK3s, "other-stack")
	if err != nil {
		t.Fatalf("changed RefreshInfrastructureIfChanged: %v", err)
	}
	if !refreshed {
		t.Fatal("stack ID change should refresh defaults")
	}

	data, err := os.ReadFile(filepath.Join(cfg.ConfigDir, "defaults", "base", "templates", "llm.yaml"))
	if err != nil {
		t.Fatalf("read llm defaults: %v", err)
	}
	if !strings.Contains(string(data), `LITELLM_MASTER_KEY: "sk-obol-other-stack"`) {
		t.Fatalf("refreshed defaults did not use new stack ID:\n%s", string(data))
	}
}

func TestDetectedBackendNameDefaultsToK3d(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}

	if got := DetectedBackendName(cfg); got != backendK3d {
		t.Fatalf("DetectedBackendName() = %q, want %q", got, backendK3d)
	}

	if err := os.WriteFile(filepath.Join(cfg.ConfigDir, stackBackendFile), []byte("k3s\n"), 0o600); err != nil {
		t.Fatalf("write backend: %v", err)
	}
	if got := DetectedBackendName(cfg); got != backendK3s {
		t.Fatalf("DetectedBackendName() = %q, want %q", got, backendK3s)
	}
}

// Kubernetes rejects loopback addresses in Endpoints (enforced since v1.33),
// so the k3s backend — which runs on the host and therefore names 127.0.0.1 as
// the Ollama host — must still resolve to a routable address. Regression test
// for `UPGRADE FAILED: cannot patch "ollama" with kind Endpoints: ... may not
// be in the loopback range`.
func TestOllamaHostIPForBackendNeverReturnsLoopback(t *testing.T) {
	ip, err := OllamaHostIPForBackend(backendK3s)
	if err != nil {
		t.Fatalf("resolve k3s ollama host IP: %v", err)
	}

	parsed := net.ParseIP(ip)
	if parsed == nil {
		t.Fatalf("resolved %q is not a valid IP address", ip)
	}

	if parsed.IsLoopback() {
		t.Fatalf("resolved %q is a loopback address; Kubernetes rejects these in Endpoints", ip)
	}
}

func TestHostPrimaryIPIsRoutable(t *testing.T) {
	ip, err := hostPrimaryIP()
	if err != nil {
		t.Skipf("no routable interface available in this environment: %v", err)
	}

	parsed := net.ParseIP(ip)
	if parsed == nil || parsed.IsLoopback() || parsed.To4() == nil {
		t.Fatalf("hostPrimaryIP returned %q, want a non-loopback IPv4 address", ip)
	}
}

func TestCheckPublishedImages_DevAndSkipPass(t *testing.T) {
	// The 404 path is covered in internal/images (ResolveChecked).
	t.Setenv("OBOL_DEVELOPMENT", "true")
	if err := CheckPublishedImages(); err != nil {
		t.Fatalf("dev mode: %v", err)
	}
	t.Setenv("OBOL_DEVELOPMENT", "")
	t.Setenv("OBOL_SKIP_IMAGE_DIGEST", "true")
	if err := CheckPublishedImages(); err != nil {
		t.Fatalf("OBOL_SKIP_IMAGE_DIGEST: %v", err)
	}
}

func TestEnsureLiteLLMMasterKeyForAdoptsLegacyKeyOnce(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}

	key, err := EnsureLiteLLMMasterKeyFor(cfg, "happy-fox", true)
	if err != nil {
		t.Fatal(err)
	}
	if key != "sk-obol-happy-fox" {
		t.Fatalf("adopted key = %q, want the pre-v0.19 sk-obol-happy-fox", key)
	}
	// Once recorded, the key is kept whatever the caller asks for.
	again, err := EnsureLiteLLMMasterKeyFor(cfg, "happy-fox", false)
	if err != nil || again != key {
		t.Fatalf("second call = %q, %v; want %q kept", again, err, key)
	}

	fresh := &config.Config{ConfigDir: t.TempDir()}
	random, err := EnsureLiteLLMMasterKeyFor(fresh, "happy-fox", false)
	if err != nil || random == "sk-obol-happy-fox" || len(random) != len("sk-obol-")+64 {
		t.Fatalf("fresh key = %q, %v; want a random 256-bit key", random, err)
	}
}

func TestInfrastructureStampTracksMasterKey(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	before, err := infrastructureStamp(cfg, "k3d", "happy-fox")
	if err != nil {
		t.Fatal(err)
	}
	changed, err := SetLiteLLMMasterKey(cfg, "sk-obol-restored")
	if err != nil || !changed {
		t.Fatalf("SetLiteLLMMasterKey = %v, %v; want changed", changed, err)
	}
	after, err := infrastructureStamp(cfg, "k3d", "happy-fox")
	if err != nil {
		t.Fatal(err)
	}
	if before == after {
		t.Fatal("stamp unchanged after the master key changed; litellm-secrets would not re-render")
	}
	if strings.Contains(after, "sk-obol-restored") {
		t.Fatal("stamp contains the raw master key")
	}
	if again, _ := SetLiteLLMMasterKey(cfg, "sk-obol-restored"); again {
		t.Fatal("setting the same key reported a change")
	}
}

func TestRotateLegacyLiteLLMMasterKey(t *testing.T) {
	for _, tc := range []struct {
		name   string
		record string // "" = no key file (pre-v0.19 stack upgraded in place)
	}{
		{name: "no key file", record: ""},
		{name: "adopted legacy key", record: "sk-obol-happy-fox"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.Config{ConfigDir: t.TempDir()}
			if tc.record != "" {
				if _, err := SetLiteLLMMasterKey(cfg, tc.record); err != nil {
					t.Fatal(err)
				}
			}
			before, _ := infrastructureStamp(cfg, "k3d", "happy-fox")

			rotated, err := RotateLegacyLiteLLMMasterKey(cfg, "happy-fox")
			if err != nil || !rotated {
				t.Fatalf("rotated = %v, %v; want a rotation", rotated, err)
			}
			key := LiteLLMMasterKey(cfg, "happy-fox")
			if key == "sk-obol-happy-fox" || len(key) != len("sk-obol-")+64 {
				t.Fatalf("key after rotation = %q, want a random 256-bit key", key)
			}
			info, err := os.Stat(filepath.Join(cfg.ConfigDir, litellmMasterKeyFile))
			if err != nil || info.Mode().Perm() != 0o600 {
				t.Fatalf("key file: %v, %v; want 0600", info, err)
			}
			if after, _ := infrastructureStamp(cfg, "k3d", "happy-fox"); after == before {
				t.Fatal("stamp unchanged: litellm-secrets would keep the legacy key")
			}

			again, err := RotateLegacyLiteLLMMasterKey(cfg, "happy-fox")
			if err != nil || again || LiteLLMMasterKey(cfg, "happy-fox") != key {
				t.Fatalf("second call rotated again (%v, %v)", again, err)
			}
		})
	}

	random := &config.Config{ConfigDir: t.TempDir()}
	key, err := EnsureLiteLLMMasterKey(random)
	if err != nil {
		t.Fatal(err)
	}
	if rotated, err := RotateLegacyLiteLLMMasterKey(random, "happy-fox"); err != nil || rotated || LiteLLMMasterKey(random, "happy-fox") != key {
		t.Fatalf("random key rotated (%v, %v)", rotated, err)
	}
}
