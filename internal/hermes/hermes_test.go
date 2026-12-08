package hermes

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/ui"
	"gopkg.in/yaml.v3"
)

func testConfig(t *testing.T) *config.Config {
	t.Helper()

	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, ".stack-id"), []byte("test-cluster"), 0o644); err != nil {
		t.Fatalf("write .stack-id: %v", err)
	}

	return &config.Config{ConfigDir: dir, DataDir: dir, BinDir: dir}
}

func TestSyncDefaultModels_BootstrapsMissingDefaultInstance(t *testing.T) {
	cfg := testConfig(t)
	wantErr := errors.New("setup called")

	origSetup := setupDefaultForModelSync
	origSync := syncDefaultForModelSync
	t.Cleanup(func() {
		setupDefaultForModelSync = origSetup
		syncDefaultForModelSync = origSync
	})

	setupDefaultForModelSync = func(got *config.Config, _ *ui.UI) error {
		if got != cfg {
			t.Fatalf("setup cfg = %p, want %p", got, cfg)
		}
		return wantErr
	}
	syncDefaultForModelSync = func(_ *config.Config, _ string, _ *ui.UI) error {
		t.Fatal("sync should not run when the default deployment is missing")
		return nil
	}

	if err := SyncDefaultModels(cfg, newTestUI()); !errors.Is(err, wantErr) {
		t.Fatalf("SyncDefaultModels() err = %v, want %v", err, wantErr)
	}
}

func TestSyncDefaultModels_SyncsExistingDefaultInstance(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(DeploymentPath(cfg, agentruntime.DefaultInstanceID), 0o755); err != nil {
		t.Fatalf("create default deployment dir: %v", err)
	}
	wantErr := errors.New("sync called")

	origSetup := setupDefaultForModelSync
	origSync := syncDefaultForModelSync
	t.Cleanup(func() {
		setupDefaultForModelSync = origSetup
		syncDefaultForModelSync = origSync
	})

	setupDefaultForModelSync = func(_ *config.Config, _ *ui.UI) error {
		t.Fatal("setup should not run when the default deployment exists")
		return nil
	}
	syncDefaultForModelSync = func(got *config.Config, id string, _ *ui.UI) error {
		if got != cfg {
			t.Fatalf("sync cfg = %p, want %p", got, cfg)
		}
		if id != agentruntime.DefaultInstanceID {
			t.Fatalf("sync id = %q, want %q", id, agentruntime.DefaultInstanceID)
		}
		return wantErr
	}

	if err := SyncDefaultModels(cfg, newTestUI()); !errors.Is(err, wantErr) {
		t.Fatalf("SyncDefaultModels() err = %v, want %v", err, wantErr)
	}
}

func TestOnboardDefaultAlreadyInstalledIsIdempotent(t *testing.T) {
	cfg := testConfig(t)
	if err := os.MkdirAll(DeploymentPath(cfg, agentruntime.DefaultInstanceID), 0o755); err != nil {
		t.Fatalf("create default deployment dir: %v", err)
	}

	origInstalled := hermesDeploymentInstalledForOnboard
	t.Cleanup(func() {
		hermesDeploymentInstalledForOnboard = origInstalled
	})

	hermesDeploymentInstalledForOnboard = func(got *config.Config, id string) (bool, error) {
		if got != cfg {
			t.Fatalf("installed cfg = %p, want %p", got, cfg)
		}
		if id != agentruntime.DefaultInstanceID {
			t.Fatalf("installed id = %q, want %q", id, agentruntime.DefaultInstanceID)
		}
		return true, nil
	}

	if err := Onboard(cfg, OnboardOptions{
		ID:        agentruntime.DefaultInstanceID,
		Sync:      true,
		IsDefault: true,
		AgentMode: true,
	}, newTestUI()); err != nil {
		t.Fatalf("Onboard(existing installed default) err = %v", err)
	}
}

// TestOnboardRejectsUnsafeID guards against the Canary402 full-surface audit
// finding: an unsanitized --id becomes a DNS label (hostname, namespace) and
// was written verbatim into /etc/hosts, so a newline in --id could inject
// arbitrary /etc/hosts lines via "sudo tee". Onboard must reject any id that
// isn't a safe DNS label before it reaches deployment/hostname construction.
func TestOnboardRejectsUnsafeID(t *testing.T) {
	invalid := []string{
		"evil\n127.0.0.1 attacker.com", // /etc/hosts line injection
		"has space",
		"has/slash",
		"-leading-dash",
	}
	for _, id := range invalid {
		cfg := testConfig(t)
		err := Onboard(cfg, OnboardOptions{ID: id}, newTestUI())
		if err == nil {
			t.Errorf("Onboard(ID=%q) = nil, want error", id)
		}
	}
}

// TestOnboardRejectsIDTooLongForDNSLabel guards against the "hermes-<id>-ui"
// DashboardHostname DNS label overflowing 63 characters: validate.Name alone
// allows a 63-char id, but Onboard derives "hermes-<id>" (and, for the
// dashboard, "hermes-<id>-ui") from it, so an id at (or near) that limit
// must be rejected here with a clear error instead of failing later with an
// opaque Kubernetes error.
func TestOnboardRejectsIDTooLongForDNSLabel(t *testing.T) {
	max := agentruntime.MaxIDLength(agentruntime.Hermes)

	tooLong := "a" + strings.Repeat("b", max) // max+1 chars, still a valid DNS label on its own
	cfg := testConfig(t)
	err := Onboard(cfg, OnboardOptions{ID: tooLong}, newTestUI())
	if err == nil {
		t.Fatalf("Onboard(ID=%d chars) = nil, want error", len(tooLong))
	}
	if !strings.Contains(err.Error(), "too long") {
		t.Errorf("error should explain the id is too long, got: %v", err)
	}
}

// TestGenerateConfig_PrimaryIsRoundTrippable guards the LiteLLM model_name
// contract end-to-end: whatever string the agent's `model.default` is set to
// MUST match a `model_name` entry in the LiteLLM ConfigMap byte-for-byte,
// because Hermes will pass it back as the `model` field on every
// chat-completion call. Stripping anywhere on this path causes the agent to
// call LiteLLM with a key that no longer matches a registered route — the
// flow-14 / ca820c9 regression.
func TestGenerateConfig_PrimaryIsRoundTrippable(t *testing.T) {
	cases := []struct {
		name    string
		primary string
	}{
		{"bare ollama tag", "llama3.1:8b"},
		{"bare claude id", "claude-opus-4-7"},
		{"bare openai id", "gpt-5.4"},
		// Wildcard-expanded entries can carry the provider prefix; the
		// agent must still send back the exact string LiteLLM published.
		{"provider-prefixed", "anthropic/claude-3-5-sonnet-latest"},
		// Custom endpoints write `model_name: <bare>` after the contract
		// fix; this case guards that the agent picks up that bare name
		// without re-namespacing.
		{"custom endpoint bare", "qwen36-fast"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := generateConfig(tc.primary, "test-litellm-token")
			if err != nil {
				t.Fatalf("generateConfig: %v", err)
			}
			var cfg map[string]any
			if err := yaml.Unmarshal(raw, &cfg); err != nil {
				t.Fatalf("yaml.Unmarshal: %v", err)
			}
			modelCfg, ok := cfg["model"].(map[string]any)
			if !ok {
				t.Fatalf("model config missing")
			}
			if got := modelCfg["default"]; got != tc.primary {
				t.Fatalf("model.default = %q, want %q (round-trip mismatch)", got, tc.primary)
			}
		})
	}
}

func TestGenerateConfig_ContextEnvKnobs(t *testing.T) {
	t.Setenv("OBOL_LLM_CONTEXT_LENGTH", "65536")
	t.Setenv("OBOL_LLM_MAX_TOKENS", "8192")

	raw, err := generateConfig("qwen36-nvfp4", "test-litellm-token")
	if err != nil {
		t.Fatalf("generateConfig() error = %v", err)
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	modelCfg, ok := cfg["model"].(map[string]any)
	if !ok {
		t.Fatalf("model config missing or wrong type: %#v", cfg["model"])
	}
	if got := modelCfg["context_length"]; got != 65536 {
		t.Fatalf("model.context_length = %#v, want 65536", got)
	}
	if got := modelCfg["max_tokens"]; got != 8192 {
		t.Fatalf("model.max_tokens = %#v, want 8192", got)
	}
}

func TestGenerateConfig_ContextEnvKnobsAbsent(t *testing.T) {
	t.Setenv("OBOL_LLM_CONTEXT_LENGTH", "")
	t.Setenv("OBOL_LLM_MAX_TOKENS", "not-a-number")

	raw, err := generateConfig("qwen36-nvfp4", "test-litellm-token")
	if err != nil {
		t.Fatalf("generateConfig() error = %v", err)
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}
	modelCfg := cfg["model"].(map[string]any)
	if _, present := modelCfg["context_length"]; present {
		t.Fatalf("model.context_length should be absent when env unset, got %#v", modelCfg["context_length"])
	}
	if _, present := modelCfg["max_tokens"]; present {
		t.Fatalf("model.max_tokens should be absent for invalid env, got %#v", modelCfg["max_tokens"])
	}
}

func TestGenerateConfig_UsesLiteLLMCustomProvider(t *testing.T) {
	raw, err := generateConfig("gpt-5.2", "test-litellm-token")
	if err != nil {
		t.Fatalf("generateConfig() error = %v", err)
	}

	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}

	modelCfg, ok := cfg["model"].(map[string]any)
	if !ok {
		t.Fatalf("model config missing or wrong type: %#v", cfg["model"])
	}

	if got := modelCfg["default"]; got != "gpt-5.2" {
		t.Fatalf("model.default = %#v, want %q", got, "gpt-5.2")
	}

	if got := modelCfg["provider"]; got != "custom" {
		t.Fatalf("model.provider = %#v, want %q", got, "custom")
	}

	if got := modelCfg["base_url"]; got != "http://litellm.llm.svc.cluster.local:4000/v1" {
		t.Fatalf("model.base_url = %#v", got)
	}

	if got := modelCfg["api_key"]; got != "test-litellm-token" {
		t.Fatalf("model.api_key = %#v, want the instance's own LiteLLM token", got)
	}

	terminalCfg, ok := cfg["terminal"].(map[string]any)
	if !ok {
		t.Fatalf("terminal config missing or wrong type: %#v", cfg["terminal"])
	}

	if got := terminalCfg["cwd"]; got != "/data/.hermes/workspace" {
		t.Fatalf("terminal.cwd = %#v, want %q", got, "/data/.hermes/workspace")
	}

	skillsCfg, ok := cfg["skills"].(map[string]any)
	if !ok {
		t.Fatalf("skills config missing or wrong type: %#v", cfg["skills"])
	}
	if got := fmt.Sprint(skillsCfg["external_dirs"]); !strings.Contains(got, "/data/.hermes/obol-skills") {
		t.Fatalf("skills.external_dirs = %#v, want Obol external skills dir", skillsCfg["external_dirs"])
	}
}

func TestGenerateValues_UsesHermesNativeNames(t *testing.T) {
	values := generateValues(
		"hermes-obol-agent",
		"hermes-obol-agent.obol.stack",
		"obol-agent.obol.stack",
		"https://agent.example.com",
		"secret-token",
		"gpt-5.2",
		[]byte("model:\n  default: gpt-5.2\n"),
	)

	for _, needle := range []string{
		"name: hermes",
		"name: hermes-config",
		"name: hermes-data",
		`API_SERVER_KEY: "secret-token"`,
		`value: "https://agent.example.com"`,
		"AGENT_NAMESPACE",
		`value: "hermes-obol-agent"`,
		"OBOL_SKILLS_DIR",
		"/data/.hermes/obol-skills",
		"/data/.hermes/logs",
		"containerPort: 8642",
		"containerPort: 9119",
		"runAsNonRoot: true",
		"runAsUser: 1000",
		"runAsGroup: 1000",
		"fsGroup: 1000",
		"fsGroupChangePolicy: Always",
		"checksum/hermes-config:",
		"init-hermes-data",
		"type: Recreate",
		`Hermes binary missing from image: /opt/hermes/.venv/bin/hermes`,
		`Hermes image is missing required extras: web,messaging,mcp,pty,cli,acp,google`,
		`import fastapi, uvicorn, telegram, mcp, ptyprocess, googleapiclient`,
		`PRAGMA quick_check`,
		`state-db-corrupt-$ts`,
		`- "/opt/hermes/.venv/bin/hermes"`,
		`- "hermes-obol-agent.obol.stack"`,
		`- "obol-agent.obol.stack"`,
		"name: hermes-dashboard",
		"name: GATEWAY_HEALTH_URL",
		// No messaging platforms are configured; the gateway stays closed.
		"name: GATEWAY_ALLOW_ALL_USERS\n                  value: \"false\"",
		"HERMES_DASHBOARD_BASIC_AUTH_USERNAME",
		"HERMES_DASHBOARD_BASIC_AUTH_PASSWORD",
		// Username is fixed; password is the agent API token (API_SERVER_KEY),
		// read from the hermes-api-server Secret.
		`value: "obol"`,
		// Must track HERMES_HOME: v2026.7.x images bake
		// HERMES_WRITE_SAFE_ROOT=/opt/data and deny all file-tool
		// writes outside the safe root.
		"name: HERMES_WRITE_SAFE_ROOT",
		"value: /data/.hermes:/tmp",
	} {
		if !strings.Contains(values, needle) {
			t.Fatalf("generateValues() missing %q:\n%s", needle, values)
		}
	}

	// Basic-auth must stay wired: non-loopback dashboard bind requires it,
	// and the password must equal the agent API token already in the Secret.
	if !strings.Contains(values, "HERMES_DASHBOARD_BASIC_AUTH_USERNAME") ||
		!strings.Contains(values, "HERMES_DASHBOARD_BASIC_AUTH_PASSWORD") {
		t.Fatalf("generateValues() missing dashboard basic-auth env wiring:\n%s", values)
	}
	// The token may appear only once: in the Secret's stringData. Every
	// container env must reference the Secret, never carry a literal.
	if n := strings.Count(values, "secret-token"); n != 1 {
		t.Fatalf("API token rendered %d times, want exactly 1 (Secret stringData only):\n%s", n, values)
	}
	assertEnvFromAPISecret(t, values, "hermes", "API_SERVER_KEY")
	assertEnvFromAPISecret(t, values, "hermes-dashboard", "HERMES_DASHBOARD_BASIC_AUTH_PASSWORD")

	// Dashboard HTTPRoute must edge-redirect Exact "/" → password-login so
	// operators can open the pretty host without hitting Hermes's broken
	// /auth/login?provider=basic path.
	for _, needle := range []string{
		"type: RequestRedirect",
		"replaceFullPath: " + DashboardPasswordLoginPath,
		"type: Exact",
		"value: /",
	} {
		if !strings.Contains(values, needle) {
			t.Fatalf("generateValues() dashboard root redirect missing %q:\n%s", needle, values)
		}
	}
	// Redirect must only live on the dashboard HTTPRoute, not the agent API route.
	firstHTTPRoute := strings.Index(values, "kind: HTTPRoute")
	if firstHTTPRoute < 0 {
		t.Fatal("expected HTTPRoute resources in generateValues()")
	}
	secondHTTPRouteRel := strings.Index(values[firstHTTPRoute+1:], "kind: HTTPRoute")
	if secondHTTPRouteRel < 0 {
		t.Fatal("expected two HTTPRoutes (agent + dashboard)")
	}
	secondHTTPRoute := firstHTTPRoute + 1 + secondHTTPRouteRel
	agentRouteYAML := values[firstHTTPRoute:secondHTTPRoute]
	if strings.Contains(agentRouteYAML, "RequestRedirect") {
		t.Fatalf("agent API HTTPRoute must not edge-redirect root:\n%s", agentRouteYAML)
	}
	dashRouteYAML := values[secondHTTPRoute:]
	if !strings.Contains(dashRouteYAML, "RequestRedirect") ||
		!strings.Contains(dashRouteYAML, "replaceFullPath: "+DashboardPasswordLoginPath) {
		t.Fatalf("dashboard HTTPRoute missing root→password-login redirect:\n%s", dashRouteYAML)
	}

	for _, banned := range []string{
		"bootstrap-hermes-install",
		"git clone",
		"uv pip install",
		"/data/.hermes/hermes-agent",
		"init-hermes-perms",
		"chown -R 1000:1000 /data",
		"runAsUser: 0",
		"checksum/hermes-skills",
		"name: hermes-skills",
		"skills.tar.gz",
		"mountPath: /etc/hermes/skills",
	} {
		if strings.Contains(values, banned) {
			t.Fatalf("generateValues() contains banned fragment %q:\n%s", banned, values)
		}
	}

	var parsed any
	if err := yaml.Unmarshal([]byte(values), &parsed); err != nil {
		t.Fatalf("generateValues() produced invalid YAML: %v\n%s", err, values)
	}
}

func TestGenerateValues_ConfigChecksumChangesWithConfig(t *testing.T) {
	first := generateValues(
		"hermes-obol-agent",
		"hermes-obol-agent.obol.stack",
		"obol-agent.obol.stack",
		"https://agent.example.com",
		"secret-token",
		"gpt-5.2",
		[]byte("model:\n  default: gpt-5.2\n"),
	)
	second := generateValues(
		"hermes-obol-agent",
		"hermes-obol-agent.obol.stack",
		"obol-agent.obol.stack",
		"https://agent.example.com",
		"secret-token",
		"gpt-5.2",
		[]byte("model:\n  default: gpt-5.3\n"),
	)

	a := extractChecksumAnnotation(t, first, "checksum/hermes-config")
	b := extractChecksumAnnotation(t, second, "checksum/hermes-config")
	if a == "" || b == "" {
		t.Fatalf("missing checksum annotation(s): first=%q second=%q", a, b)
	}
	if a == b {
		t.Fatalf("checksum/hermes-config did not change when config changed: %s", a)
	}
}

func TestDashboardHostname_UsesDefaultAgentHostAndHermesUIHostForNamedInstances(t *testing.T) {
	tests := []struct {
		id   string
		want string
	}{
		{
			id:   "obol-agent",
			want: "obol-agent.obol.stack",
		},
		{
			id:   "research-agent",
			want: "hermes-research-agent-ui.obol.stack",
		},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			if got := dashboardHostname(tt.id); got != tt.want {
				t.Fatalf("dashboardHostname(%q) = %q, want %q", tt.id, got, tt.want)
			}
		})
	}
}

func TestDashboardAccessGuidance_NamesPrettyURLAndTokenPassword(t *testing.T) {
	id := "obol-agent"
	lines := dashboardAccessGuidance(id)
	joined := strings.Join(lines, "\n")

	for _, needle := range []string{
		"Dashboard: http://obol-agent.obol.stack",
		DashboardPasswordLoginPath,
		"Username: " + DashboardBasicAuthUsername,
		"obol agent auth " + id,
		"Password:",
	} {
		if !strings.Contains(joined, needle) {
			t.Fatalf("dashboardAccessGuidance missing %q:\n%s", needle, joined)
		}
	}

	// Primary line is the pretty host (edge-redirected), not only the form path.
	if !strings.HasPrefix(lines[0], "Dashboard: http://obol-agent.obol.stack") {
		t.Fatalf("first guidance line should be pretty Dashboard URL, got %q", lines[0])
	}
	if strings.HasPrefix(lines[0], "Dashboard: http://obol-agent.obol.stack/auth/") {
		t.Fatalf("primary Dashboard URL should be host root, not form path: %q", lines[0])
	}
}

func extractChecksumAnnotation(t *testing.T, values, key string) string {
	t.Helper()
	var doc struct {
		Resources []map[string]any `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatalf("generateValues produced invalid YAML: %v\n%s", err, values)
	}
	for _, res := range doc.Resources {
		if res["kind"] != "Deployment" {
			continue
		}
		spec, _ := res["spec"].(map[string]any)
		template, _ := spec["template"].(map[string]any)
		metadata, _ := template["metadata"].(map[string]any)
		annotations, _ := metadata["annotations"].(map[string]any)
		if got, _ := annotations[key].(string); got != "" {
			return got
		}
	}
	return ""
}

func TestResolveCLIInvocation_DefaultsToObolAgent(t *testing.T) {
	cfg := testConfig(t)
	mkdirInstance(t, cfg, agentruntime.DefaultInstanceID)
	mkdirInstance(t, cfg, "research")

	id, args, err := ResolveCLIInvocation(cfg, []string{"skills", "list"})
	if err != nil {
		t.Fatalf("ResolveCLIInvocation() error = %v", err)
	}
	if id != agentruntime.DefaultInstanceID {
		t.Fatalf("id = %q, want %q", id, agentruntime.DefaultInstanceID)
	}
	if !reflect.DeepEqual(args, []string{"skills", "list"}) {
		t.Fatalf("args = %#v", args)
	}
}

func TestResolveCLIInvocation_UsesExplicitAgent(t *testing.T) {
	cfg := testConfig(t)
	mkdirInstance(t, cfg, agentruntime.DefaultInstanceID)
	mkdirInstance(t, cfg, "research")

	id, args, err := ResolveCLIInvocation(cfg, []string{"--agent", "research", "config", "show"})
	if err != nil {
		t.Fatalf("ResolveCLIInvocation() error = %v", err)
	}
	if id != "research" {
		t.Fatalf("id = %q, want research", id)
	}
	if !reflect.DeepEqual(args, []string{"config", "show"}) {
		t.Fatalf("args = %#v", args)
	}
}

func TestResolveCLIInvocation(t *testing.T) {
	tests := []struct {
		name      string
		instances []string
		input     []string
		envAgent  string
		wantID    string
		wantArgs  []string
		wantErr   string
	}{
		{
			name:    "no instances",
			input:   []string{"version"},
			wantErr: "no Hermes instances found",
		},
		{
			name:      "single instance fallback",
			instances: []string{"solo"},
			input:     []string{"version"},
			wantID:    "solo",
			wantArgs:  []string{"version"},
		},
		{
			name:      "multiple non-default instances require selector",
			instances: []string{"research", "ops"},
			input:     []string{"version"},
			wantErr:   "multiple Hermes instances found",
		},
		{
			name:      "explicit agent equals syntax",
			instances: []string{agentruntime.DefaultInstanceID, "research"},
			input:     []string{"--agent=research", "config", "show"},
			wantID:    "research",
			wantArgs:  []string{"config", "show"},
		},
		{
			name:      "separator preserves native flags",
			instances: []string{agentruntime.DefaultInstanceID},
			input:     []string{"--agent", agentruntime.DefaultInstanceID, "--", "--help"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"--help"},
		},
		{
			name:      "leading separator without selector",
			instances: []string{agentruntime.DefaultInstanceID},
			input:     []string{"--", "--help"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"--help"},
		},
		{
			name:      "later --agent belongs to hermes",
			instances: []string{agentruntime.DefaultInstanceID, "research"},
			input:     []string{"chat", "-q", "--agent=x", "--", "--agent", "y"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"chat", "-q", "--agent=x", "--", "--agent", "y"},
		},
		{
			name:      "separator escapes a hermes --agent",
			instances: []string{agentruntime.DefaultInstanceID},
			input:     []string{"--", "--agent", "x", "chat"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"--agent", "x", "chat"},
		},
		{
			name:      "OBOL_AGENT selects instance",
			instances: []string{agentruntime.DefaultInstanceID, "research"},
			envAgent:  "research",
			input:     []string{"chat"},
			wantID:    "research",
			wantArgs:  []string{"chat"},
		},
		{
			name:      "leading --agent beats OBOL_AGENT",
			instances: []string{agentruntime.DefaultInstanceID, "research"},
			envAgent:  "research",
			input:     []string{"--agent", agentruntime.DefaultInstanceID, "chat"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"chat"},
		},
		{
			name:      "missing agent value",
			instances: []string{agentruntime.DefaultInstanceID},
			input:     []string{"--agent"},
			wantErr:   "--agent requires an instance name",
		},
		{
			name:      "second --agent is passed to hermes",
			instances: []string{agentruntime.DefaultInstanceID, "research"},
			input:     []string{"--agent", agentruntime.DefaultInstanceID, "--agent=research", "version"},
			wantID:    agentruntime.DefaultInstanceID,
			wantArgs:  []string{"--agent=research", "version"},
		},
		{
			name:      "unknown explicit agent",
			instances: []string{agentruntime.DefaultInstanceID},
			input:     []string{"--agent", "missing", "version"},
			wantErr:   `Hermes instance "missing" not found`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := testConfig(t)
			for _, id := range tt.instances {
				mkdirInstance(t, cfg, id)
			}
			t.Setenv(AgentEnvVar, tt.envAgent)

			gotID, gotArgs, err := ResolveCLIInvocation(cfg, tt.input)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("error = %q, want substring %q", err.Error(), tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("ResolveCLIInvocation() error = %v", err)
			}
			if gotID != tt.wantID {
				t.Fatalf("id = %q, want %q", gotID, tt.wantID)
			}
			if !reflect.DeepEqual(gotArgs, tt.wantArgs) {
				t.Fatalf("args = %#v, want %#v", gotArgs, tt.wantArgs)
			}
		})
	}
}

func mkdirInstance(t *testing.T, cfg *config.Config, id string) {
	t.Helper()
	if err := os.MkdirAll(DeploymentPath(cfg, id), 0o755); err != nil {
		t.Fatalf("create Hermes instance %q: %v", id, err)
	}
}

func TestGenerateConfig_PayAgentTerminalNoTirithAllowlist(t *testing.T) {
	raw, err := generateConfig("claude-sonnet-4-6", "test-litellm-token")
	if err != nil {
		t.Fatalf("generateConfig: %v", err)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("yaml.Unmarshal: %v", err)
	}
	// Hermes v0.22.0 removed the tirith scanner; its allowlist rule is dead.
	if v, ok := cfg["command_allowlist"]; ok {
		t.Fatalf("command_allowlist = %#v, want unset (tirith is gone upstream)", v)
	}
	term, ok := cfg["terminal"].(map[string]any)
	if !ok {
		t.Fatal("terminal config missing")
	}
	if term["timeout"] != 3600 {
		t.Fatalf("terminal.timeout = %v, want 3600 for pay-agent", term["timeout"])
	}
}

func TestMergePreservedHermesConfigKeys_UnionsAllowlist(t *testing.T) {
	cfg := testConfig(t)
	id := "obol-agent"
	home := agentruntime.HomePath(cfg, agentruntime.Hermes, id)
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatalf("mkdir home: %v", err)
	}
	existing := []byte("command_allowlist:\n  - tirith:lookalike_tld\n  - custom:rule\n")
	if err := os.WriteFile(filepath.Join(home, "config.yaml"), existing, 0o600); err != nil {
		t.Fatalf("write existing config: %v", err)
	}
	generated, err := generateConfig("claude-sonnet-4-6", "test-litellm-token")
	if err != nil {
		t.Fatalf("generateConfig: %v", err)
	}
	merged, err := mergePreservedHermesConfigKeys(cfg, id, generated)
	if err != nil {
		t.Fatalf("mergePreservedHermesConfigKeys: %v", err)
	}
	var out map[string]any
	if err := yaml.Unmarshal(merged, &out); err != nil {
		t.Fatalf("yaml.Unmarshal merged: %v", err)
	}
	got := stringSliceFromConfig(out["command_allowlist"])
	// Operator rules survive; the retired obol-rendered tirith rule does not.
	want := []string{"custom:rule"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("command_allowlist = %#v, want %#v", got, want)
	}
}

// assertEnvFromAPISecret parses the rendered values and asserts that env var
// envName on container containerName is sourced from
// secretKeyRef{hermes-api-server, API_SERVER_KEY} with no literal value.
func assertEnvFromAPISecret(t *testing.T, values, containerName, envName string) {
	t.Helper()
	var doc struct {
		Resources []struct {
			Kind string `yaml:"kind"`
			Spec struct {
				Template struct {
					Spec struct {
						Containers []struct {
							Name string `yaml:"name"`
							Env  []struct {
								Name      string  `yaml:"name"`
								Value     *string `yaml:"value"`
								ValueFrom *struct {
									SecretKeyRef *struct {
										Name string `yaml:"name"`
										Key  string `yaml:"key"`
									} `yaml:"secretKeyRef"`
								} `yaml:"valueFrom"`
							} `yaml:"env"`
						} `yaml:"containers"`
					} `yaml:"spec"`
				} `yaml:"template"`
			} `yaml:"spec"`
		} `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatalf("parse values: %v", err)
	}
	for _, r := range doc.Resources {
		if r.Kind != "Deployment" {
			continue
		}
		for _, c := range r.Spec.Template.Spec.Containers {
			if c.Name != containerName {
				continue
			}
			for _, e := range c.Env {
				if e.Name != envName {
					continue
				}
				if e.Value != nil {
					t.Fatalf("%s/%s must not be a literal value", containerName, envName)
				}
				if e.ValueFrom == nil || e.ValueFrom.SecretKeyRef == nil ||
					e.ValueFrom.SecretKeyRef.Name != "hermes-api-server" ||
					e.ValueFrom.SecretKeyRef.Key != "API_SERVER_KEY" {
					t.Fatalf("%s/%s must use secretKeyRef hermes-api-server/API_SERVER_KEY", containerName, envName)
				}
				return
			}
			t.Fatalf("container %s missing env %s", containerName, envName)
		}
	}
	t.Fatalf("Deployment container %s not found", containerName)
}

// Every container in the default agent's Deployment sets a memory request
// and limit, like the controller's sub-agents.
func TestGenerateValues_MemoryLimits(t *testing.T) {
	values := generateValues("hermes-obol-agent", "h.obol.stack", "d.obol.stack", "", "tok", "m",
		[]byte("model:\n  default: m\n"))

	var doc struct {
		Resources []map[string]any `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatal(err)
	}

	checked := 0
	for _, r := range doc.Resources {
		if r["kind"] != "Deployment" {
			continue
		}

		pod := r["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		for _, field := range []string{"initContainers", "containers"} {
			list, _ := pod[field].([]any)
			for _, c := range list {
				cm := c.(map[string]any)
				res, _ := cm["resources"].(map[string]any)
				req, _ := res["requests"].(map[string]any)
				lim, _ := res["limits"].(map[string]any)
				if req["memory"] == nil || lim["memory"] == nil {
					t.Errorf("container %v: memory requests %v, limits %v; want both", cm["name"], req, lim)
				}
				checked++
			}
		}
	}

	if checked < 3 {
		t.Errorf("checked %d containers, want init + hermes + dashboard", checked)
	}
}

// v0.2x Hermes images no longer bake HERMES_DISABLE_LAZY_INSTALLS=1 and
// default security.allow_lazy_installs to true: without the env, every boot
// would fetch catalog "default" plugins and their deps into the PVC.
func TestGenerateValues_DisablesLazyInstalls(t *testing.T) {
	values := generateValues("hermes-obol-agent", "h.obol.stack", "d.obol.stack", "", "tok", "m",
		[]byte("model:\n  default: m\n"))

	var doc struct {
		Resources []map[string]any `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatal(err)
	}

	seen := map[string]bool{}
	for _, r := range doc.Resources {
		if r["kind"] != "Deployment" {
			continue
		}
		pod := r["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		for _, c := range pod["containers"].([]any) {
			cm := c.(map[string]any)
			name, _ := cm["name"].(string)
			env, _ := cm["env"].([]any)
			for _, e := range env {
				em := e.(map[string]any)
				if em["name"] == "HERMES_DISABLE_LAZY_INSTALLS" && em["value"] == "1" {
					seen[name] = true
				}
			}
		}
	}
	for _, name := range []string{"hermes", "hermes-dashboard"} {
		if !seen[name] {
			t.Errorf("container %s: missing HERMES_DISABLE_LAZY_INSTALLS=1", name)
		}
	}
}

func TestGenerateValuesWithSignerAuth_RendersSignerIsolationAndAuthSecret(t *testing.T) {
	values := generateValuesWithSignerAuth(
		"hermes-obol-agent", "h.obol.stack", "d.obol.stack", "", "gw-tok", "sig-tok", "m",
		[]byte("model:\n  default: m\n"),
	)

	var doc struct {
		Resources []map[string]any `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatalf("invalid YAML: %v\n%s", err, values)
	}

	var sawSecret, sawSignerNetPol, sawHermesNetPol bool
	for _, r := range doc.Resources {
		meta, _ := r["metadata"].(map[string]any)
		name, _ := meta["name"].(string)
		switch r["kind"] {
		case "Secret":
			if name == signerAuthSecretName {
				sawSecret = true
			}
		case "NetworkPolicy":
			if name == "remote-signer-isolation" {
				sawSignerNetPol = true
			}
			if name == "hermes-ingress" {
				sawHermesNetPol = true
			}
		}
	}
	if !sawSecret || !sawSignerNetPol || !sawHermesNetPol {
		t.Fatalf("missing expected security resources: secret=%v signerNetPol=%v hermesNetPol=%v", sawSecret, sawSignerNetPol, sawHermesNetPol)
	}
	if !strings.Contains(values, "name: REMOTE_SIGNER_TOKEN") {
		t.Fatal("hermes container missing REMOTE_SIGNER_TOKEN env")
	}
}

// The dashboard's gateway probe authenticates /health/detailed with
// API_SERVER_KEY; it must come from the Secret, never as a literal.
func TestGenerateValues_DashboardHasAPIServerKeyFromSecret(t *testing.T) {
	values := generateValues("hermes-obol-agent", "h.obol.stack", "d.obol.stack", "", "tok-literal", "m",
		[]byte("model:\n  default: m\n"))

	var doc struct {
		Resources []map[string]any `yaml:"resources"`
	}
	if err := yaml.Unmarshal([]byte(values), &doc); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range doc.Resources {
		if r["kind"] != "Deployment" {
			continue
		}
		pod := r["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
		for _, c := range pod["containers"].([]any) {
			cm := c.(map[string]any)
			if cm["name"] != "hermes-dashboard" {
				continue
			}
			env, _ := cm["env"].([]any)
			for _, e := range env {
				em := e.(map[string]any)
				if em["name"] != "API_SERVER_KEY" {
					continue
				}
				if _, literal := em["value"]; literal {
					t.Fatal("dashboard API_SERVER_KEY is a literal value")
				}
				ref := em["valueFrom"].(map[string]any)["secretKeyRef"].(map[string]any)
				if ref["name"] != "hermes-api-server" || ref["key"] != "API_SERVER_KEY" {
					t.Fatalf("dashboard API_SERVER_KEY ref = %v", ref)
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatal("hermes-dashboard has no API_SERVER_KEY env")
	}
}
