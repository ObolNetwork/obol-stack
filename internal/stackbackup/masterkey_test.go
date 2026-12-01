package stackbackup

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/config"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

func TestSyncRestoredMasterKey(t *testing.T) {
	cfg := &config.Config{ConfigDir: t.TempDir()}
	keyFile := filepath.Join(cfg.ConfigDir, ".litellm-master-key")
	// The target stack minted its own random key at init.
	if err := os.WriteFile(keyFile, []byte("sk-obol-random\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	secret := `{"apiVersion":"v1","kind":"Secret","metadata":{"name":"litellm-secrets","namespace":"llm"},` +
		`"data":{"LITELLM_MASTER_KEY":"` + base64.StdEncoding.EncodeToString([]byte("sk-obol-happy-fox")) + `"}}`
	syncRestoredMasterKey(cfg, []byte(secret), ui.New(false))

	data, err := os.ReadFile(keyFile)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(data)); got != "sk-obol-happy-fox" {
		t.Fatalf("key file = %q, want the restored sk-obol-happy-fox", got)
	}

	// A secret without the key leaves the file alone.
	syncRestoredMasterKey(cfg, []byte(`{"data":{"OPENAI_API_KEY":"eA=="}}`), ui.New(false))
	if data, _ := os.ReadFile(keyFile); strings.TrimSpace(string(data)) != "sk-obol-happy-fox" {
		t.Fatalf("key file changed by a secret without LITELLM_MASTER_KEY: %q", data)
	}
}
