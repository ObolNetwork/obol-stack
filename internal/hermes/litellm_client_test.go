package hermes

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

func TestEnsureLiteLLMToken_MintsOnceWith0600(t *testing.T) {
	dir := t.TempDir()
	first, err := ensureLiteLLMToken(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != 32 {
		t.Fatalf("token length = %d", len(first))
	}
	info, err := os.Stat(litellmTokenPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, want 0600", info.Mode().Perm())
	}
	again, err := ensureLiteLLMToken(dir)
	if err != nil || again != first {
		t.Fatalf("token changed: %q -> %q (%v)", first, again, err)
	}
}

func TestLiteLLMClientEntry_AllModelsHashOnly(t *testing.T) {
	raw, err := litellmClientEntry("obol-agent", "tok")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, `"tok"`) {
		t.Fatalf("entry carries the raw token: %s", raw)
	}
	var entry struct {
		Alias       string   `json:"alias"`
		TokenSHA256 string   `json:"token_sha256"`
		Models      []string `json:"models"`
	}
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte("tok"))
	if entry.Alias != "hermes-obol-agent" || entry.TokenSHA256 != hex.EncodeToString(sum[:]) || entry.Models == nil || len(entry.Models) != 0 {
		t.Fatalf("entry = %s", raw)
	}
	if got := litellmClientKey("obol-agent"); got != "hermes-obol-agent.json" {
		t.Fatalf("key = %q", got)
	}
}

// fakeKubectl answers `get` with getOutput and appends every patch's args
// to the returned file.
func fakeKubectl(t *testing.T, getOutput string) (bin, patches string) {
	t.Helper()
	dir := t.TempDir()
	out := filepath.Join(dir, "get.json")
	if err := os.WriteFile(out, []byte(getOutput), 0o600); err != nil {
		t.Fatal(err)
	}
	patches = filepath.Join(dir, "patches")
	bin = filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\ncase \"$1\" in\n" +
		"get) cat '" + out + "' ;;\n" +
		"patch) printf '%s\\n' \"$*\" >> '" + patches + "' ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, patches
}

func TestSetLiteLLMClientEntry_PatchesOnlyOwnKeyAsObol(t *testing.T) {
	bin, patches := fakeKubectl(t, `{"data":{"agent-agent-x.json":"{}"}}`)
	entry := `{"alias":"hermes-obol-agent"}`

	if _, err := setLiteLLMClientEntry(bin, "kubeconfig", "hermes-obol-agent.json", &entry); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(patches)
	if err != nil {
		t.Fatalf("no patch: %v", err)
	}
	got := string(data)
	for _, want := range []string{"configmap litellm-clients -n llm", "--type=merge", `{"data":{"hermes-obol-agent.json":"{\"alias\":\"hermes-obol-agent\"}"}}`, "--field-manager=obol"} {
		if !strings.Contains(got, want) {
			t.Errorf("patch missing %q: %s", want, got)
		}
	}
	if strings.Contains(got, "agent-agent-x.json") || strings.Contains(got, "field-manager=helm") {
		t.Errorf("patch touches another key or uses helm's manager: %s", got)
	}
}

func TestSetLiteLLMClientEntry_NoOpWhenCurrentAndRemoves(t *testing.T) {
	entry := `{"alias":"hermes-obol-agent"}`
	current, _ := json.Marshal(map[string]any{"data": map[string]string{"hermes-obol-agent.json": entry}})
	bin, patches := fakeKubectl(t, string(current))

	if _, err := setLiteLLMClientEntry(bin, "kubeconfig", "hermes-obol-agent.json", &entry); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(patches); !os.IsNotExist(err) {
		t.Fatal("patched an unchanged registration")
	}

	if _, err := setLiteLLMClientEntry(bin, "kubeconfig", "hermes-obol-agent.json", nil); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(patches)
	if !strings.Contains(string(data), `{"data":{"hermes-obol-agent.json":null}}`) {
		t.Fatalf("removal patch = %s", data)
	}
}

func TestSetLiteLLMClientEntry_MissingConfigMap(t *testing.T) {
	bin, _ := fakeKubectl(t, "")
	entry := "{}"
	if _, err := setLiteLLMClientEntry(bin, "kubeconfig", "hermes-obol-agent.json", &entry); !errors.Is(err, errNoLiteLLMClients) {
		t.Fatalf("err = %v, want errNoLiteLLMClients", err)
	}
	if _, err := setLiteLLMClientEntry(bin, "kubeconfig", "hermes-obol-agent.json", nil); !errors.Is(err, errNoLiteLLMClients) {
		t.Fatalf("removal err = %v", err)
	}
}

// The token must be registered before any file carrying it is written:
// writeDeploymentFiles also rewrites the live config.yaml on the agent's PVC.
// When registration fails (older cluster), nothing is rewritten.
// (syncDeployment and the warm Onboard path follow the same order; they are
// not driven here because they also touch /etc/hosts.)
func TestRefreshIfChanged_RegistersTokenBeforeWritingConfig(t *testing.T) {
	cfg := testConfig(t)
	id := "quant"
	deploymentDir := DeploymentPath(cfg, id)
	if err := os.MkdirAll(deploymentDir, 0o755); err != nil {
		t.Fatal(err)
	}

	orig := registerLiteLLMClient
	t.Cleanup(func() { registerLiteLLMClient = orig })
	var registered []string
	registerLiteLLMClient = func(_ *config.Config, gotID, dir string, _ *ui.UI) error {
		registered = append(registered, gotID)
		if _, err := ensureLiteLLMToken(dir); err != nil {
			return err
		}
		return errNoLiteLLMClients
	}

	err := RefreshIfChanged(cfg, id, ui.New(false))
	if !errors.Is(err, errNoLiteLLMClients) {
		t.Fatalf("err = %v, want the registration error", err)
	}
	if len(registered) != 1 || registered[0] != id {
		t.Fatalf("registered = %v", registered)
	}
	if _, err := os.Stat(filepath.Join(agentruntime.HomePath(cfg, agentruntime.Hermes, id), "config.yaml")); !os.IsNotExist(err) {
		t.Fatalf("live Hermes config written before the token was registered (stat err %v)", err)
	}
	if _, err := os.Stat(filepath.Join(deploymentDir, valuesFileName)); !os.IsNotExist(err) {
		t.Fatal("values file written before the token was registered")
	}
}

// fakeLiteLLMPods is a kubectl that annotates, lists two running litellm
// pods, and makes their mounted entry match only from the third exec on.
func fakeLiteLLMPods(t *testing.T, entry string) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	calls = filepath.Join(dir, "calls")
	count := filepath.Join(dir, "count")
	want := filepath.Join(dir, "entry")
	if err := os.WriteFile(want, []byte(entry), 0o600); err != nil {
		t.Fatal(err)
	}
	bin = filepath.Join(dir, "kubectl")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + calls + "'\ncase \"$1\" in\n" +
		"annotate) ;;\n" +
		"get) printf 'litellm-a litellm-b' ;;\n" +
		"exec) n=$(cat '" + count + "' 2>/dev/null || echo 0); n=$((n+1)); echo $n > '" + count + "'\n" +
		"  if [ $n -ge 3 ]; then cat '" + want + "'; else printf '{}'; fi ;;\n" +
		"*) exit 1 ;;\nesac\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

func TestWaitForLiteLLMClient_NudgesPodsAndWaitsForTheEntry(t *testing.T) {
	entry := `{"alias":"hermes-obol-agent","token_sha256":"ab","models":[]}`
	bin, calls := fakeLiteLLMPods(t, entry)

	if err := waitForLiteLLMClient(bin, "kubeconfig", "hermes-obol-agent.json", entry, 30*time.Second); err != nil {
		t.Fatalf("wait: %v", err)
	}
	raw, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	log := string(raw)
	if !strings.HasPrefix(log, "annotate pods -n llm -l app=litellm obol.org/litellm-clients=") {
		t.Fatalf("first call is not the pod nudge:\n%s", log)
	}
	if !strings.Contains(log, "exec -n llm litellm-b -c litellm -- python3") {
		t.Fatalf("did not check every pod:\n%s", log)
	}
	if strings.Contains(log, "token") && strings.Contains(log, "sk-") {
		t.Fatalf("a token reached a command line:\n%s", log)
	}
}

func TestWaitForLiteLLMClient_TimesOut(t *testing.T) {
	bin, _ := fakeLiteLLMPods(t, `{"never":"matches"}`)
	if err := waitForLiteLLMClient(bin, "kubeconfig", "k.json", `{"other":1}`, 0); err == nil {
		t.Fatal("want a timeout error")
	}
}
