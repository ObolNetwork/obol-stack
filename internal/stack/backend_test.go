package stack

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/config"
	stackdefaults "github.com/ObolNetwork/obol-stack/internal/defaults"
	"github.com/ObolNetwork/obol-stack/internal/embed"
	"github.com/ObolNetwork/obol-stack/internal/ui"
)

// Compile-time interface compliance checks
var (
	_ Backend = (*K3dBackend)(nil)
	_ Backend = (*K3sBackend)(nil)
)

func TestNewBackend(t *testing.T) {
	tests := []struct {
		name        string
		input       string
		wantName    string
		wantErr     bool
		errContains string
	}{
		{name: "k3d backend", input: "k3d", wantName: "k3d"},
		{name: "k3s backend", input: "k3s", wantName: "k3s"},
		{name: "unknown backend", input: "docker", wantErr: true, errContains: "unknown backend"},
		{name: "empty string", input: "", wantErr: true, errContains: "unknown backend"},
		{name: "case sensitive", input: "K3D", wantErr: true, errContains: "unknown backend"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			backend, err := NewBackend(tt.input)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("NewBackend(%q) = nil error, want error containing %q", tt.input, tt.errContains)
				}

				if !strings.Contains(err.Error(), tt.errContains) {
					t.Errorf("NewBackend(%q) error = %q, want containing %q", tt.input, err.Error(), tt.errContains)
				}

				return
			}

			if err != nil {
				t.Fatalf("NewBackend(%q) unexpected error: %v", tt.input, err)
			}

			if backend.Name() != tt.wantName {
				t.Errorf("NewBackend(%q).Name() = %q, want %q", tt.input, backend.Name(), tt.wantName)
			}
		})
	}
}

func TestK3dBackendName(t *testing.T) {
	b := &K3dBackend{}
	if got := b.Name(); got != BackendK3d {
		t.Errorf("K3dBackend.Name() = %q, want %q", got, BackendK3d)
	}
}

func TestK3sBackendName(t *testing.T) {
	b := &K3sBackend{}
	if got := b.Name(); got != BackendK3s {
		t.Errorf("K3sBackend.Name() = %q, want %q", got, BackendK3s)
	}
}

func TestK3dBackendDataDir(t *testing.T) {
	// k3d DataDir must always return "/data" regardless of cfg.DataDir,
	// because k3d mounts the host data dir to /data inside the container.
	tests := []struct {
		name    string
		dataDir string
	}{
		{name: "absolute path", dataDir: "/home/user/.local/share/obol"},
		{name: "relative path", dataDir: ".workspace/data"},
		{name: "empty string", dataDir: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b := &K3dBackend{}

			cfg := &config.Config{DataDir: tt.dataDir}
			if got := b.DataDir(cfg); got != "/data" {
				t.Errorf("K3dBackend.DataDir() = %q, want %q (must always be /data for Docker mount)", got, "/data")
			}
		})
	}
}

func TestK3sBackendDataDir(t *testing.T) {
	// k3s DataDir must return an absolute version of cfg.DataDir,
	// because k3s runs directly on the host.
	b := &K3sBackend{}

	t.Run("absolute path passthrough", func(t *testing.T) {
		cfg := &config.Config{DataDir: "/home/user/.local/share/obol"}

		got := b.DataDir(cfg)
		if got != "/home/user/.local/share/obol" {
			t.Errorf("K3sBackend.DataDir() = %q, want %q", got, "/home/user/.local/share/obol")
		}
	})

	t.Run("relative path resolved to absolute", func(t *testing.T) {
		cfg := &config.Config{DataDir: "relative/path"}

		got := b.DataDir(cfg)
		if !filepath.IsAbs(got) {
			t.Errorf("K3sBackend.DataDir() = %q, want absolute path", got)
		}

		if !strings.HasSuffix(got, "relative/path") {
			t.Errorf("K3sBackend.DataDir() = %q, want suffix %q", got, "relative/path")
		}
	})
}

func TestSaveAndLoadBackend(t *testing.T) {
	tests := []struct {
		name     string
		backend  string
		wantName string
	}{
		{name: "save k3s load k3s", backend: "k3s", wantName: "k3s"},
		{name: "save k3d load k3d", backend: "k3d", wantName: "k3d"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			cfg := &config.Config{ConfigDir: tmpDir}

			if err := SaveBackend(cfg, tt.backend); err != nil {
				t.Fatalf("SaveBackend() error: %v", err)
			}

			backend, err := LoadBackend(cfg)
			if err != nil {
				t.Fatalf("LoadBackend() error: %v", err)
			}

			if backend.Name() != tt.wantName {
				t.Errorf("LoadBackend().Name() = %q, want %q", backend.Name(), tt.wantName)
			}
		})
	}
}

func TestLoadBackendFallsBackToK3d(t *testing.T) {
	// When no .stack-backend file exists, LoadBackend must return k3d
	// for backward compatibility with existing stacks.
	tmpDir := t.TempDir()
	cfg := &config.Config{ConfigDir: tmpDir}

	backend, err := LoadBackend(cfg)
	if err != nil {
		t.Fatalf("LoadBackend() error: %v", err)
	}

	if backend.Name() != BackendK3d {
		t.Errorf("LoadBackend() with no file = %q, want %q (backward compat)", backend.Name(), BackendK3d)
	}
}

func TestLoadBackendWithWhitespace(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{ConfigDir: tmpDir}

	// Write file with trailing newline and whitespace
	path := filepath.Join(tmpDir, stackBackendFile)
	if err := os.WriteFile(path, []byte("k3s\n  "), 0o644); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}

	backend, err := LoadBackend(cfg)
	if err != nil {
		t.Fatalf("LoadBackend() error: %v", err)
	}

	if backend.Name() != BackendK3s {
		t.Errorf("LoadBackend() = %q, want %q", backend.Name(), BackendK3s)
	}
}

func TestLoadBackendInvalidName(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{ConfigDir: tmpDir}

	path := filepath.Join(tmpDir, stackBackendFile)
	if err := os.WriteFile(path, []byte("docker-swarm"), 0o644); err != nil {
		t.Fatalf("WriteFile error: %v", err)
	}

	_, err := LoadBackend(cfg)
	if err == nil {
		t.Fatal("LoadBackend() with invalid backend name should return error")
	}

	if !strings.Contains(err.Error(), "unknown backend") {
		t.Errorf("LoadBackend() error = %q, want containing %q", err.Error(), "unknown backend")
	}
}

func TestK3dBackendInit(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{
		ConfigDir: tmpDir,
		DataDir:   filepath.Join(tmpDir, "data"),
	}

	b := &K3dBackend{}
	stubBridgeAddr(t, "")
	t.Setenv(BindAddressEnv, "")

	u := ui.New(false)
	if err := b.Init(cfg, u, "test-stack", false); err != nil {
		t.Fatalf("K3dBackend.Init() error: %v", err)
	}

	// Verify config file was written
	configPath := filepath.Join(tmpDir, k3dConfigFile)

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read generated config: %v", err)
	}

	content := string(data)

	// Verify placeholders were replaced
	if strings.Contains(content, "{{STACK_ID}}") {
		t.Error("Config still contains {{STACK_ID}} placeholder")
	}

	if strings.Contains(content, "{{DATA_DIR}}") {
		t.Error("Config still contains {{DATA_DIR}} placeholder")
	}

	if strings.Contains(content, "{{CONFIG_DIR}}") {
		t.Error("Config still contains {{CONFIG_DIR}} placeholder")
	}

	// Verify actual values are present
	if !strings.Contains(content, "test-stack") {
		t.Error("Config does not contain stack ID 'test-stack'")
	}

	// Verify paths are absolute
	if !strings.Contains(content, tmpDir) {
		t.Errorf("Config does not contain absolute data dir path %q", tmpDir)
	}

	// Verify loopback bind defaults on both kubeAPI and ingress ports.
	if !strings.Contains(content, `hostIP: "127.0.0.1"`) {
		t.Errorf("k3d config missing loopback kubeAPI hostIP:\n%s", content)
	}
	if !strings.Contains(content, "127.0.0.1:") {
		t.Errorf("k3d config missing 127.0.0.1: ingress port prefix:\n%s", content)
	}
}

func stubBridgeAddr(t *testing.T, addr string) {
	t.Helper()
	orig := defaultBridgeAddrFn
	defaultBridgeAddrFn = func() string { return addr }
	t.Cleanup(func() { defaultBridgeAddrFn = orig })
}

func TestResolveBindAddresses(t *testing.T) {
	t.Setenv(BindAddressEnv, "")

	stubBridgeAddr(t, "")
	got, err := resolveBindAddresses("")
	if err != nil || len(got) != 1 || got[0].String() != "127.0.0.1" {
		t.Fatalf("default without docker0 = %v, %v; want [127.0.0.1]", got, err)
	}

	stubBridgeAddr(t, "172.17.0.1")
	got, err = resolveBindAddresses("")
	if err != nil || len(got) != 2 || got[1].String() != "172.17.0.1" {
		t.Fatalf("default with docker0 = %v, %v; want [127.0.0.1 172.17.0.1]", got, err)
	}

	t.Setenv(BindAddressEnv, "0.0.0.0")
	got, err = resolveBindAddresses("")
	if err != nil || len(got) != 1 || !got[0].IsUnspecified() {
		t.Fatalf("env 0.0.0.0 = %v, %v", got, err)
	}

	got, err = resolveBindAddresses(" 127.0.0.1 , 127.0.0.1,::1 ")
	if err != nil || len(got) != 2 {
		t.Fatalf("dedup list = %v, %v; want 2 addresses", got, err)
	}

	for _, bad := range []string{"not-an-ip", "0.0.0.0,127.0.0.1", ",", "localhost"} {
		if _, err := resolveBindAddresses(bad); err == nil {
			t.Errorf("resolveBindAddresses(%q) = nil error, want error", bad)
		}
	}
}

func TestApplyBindAddresses_ExtraAddressGetsIngressAndAPI(t *testing.T) {
	addrs, err := resolveBindAddresses("127.0.0.1,172.17.0.1")
	if err != nil {
		t.Fatal(err)
	}
	out, err := applyBindAddresses(embed.K3dConfig, addrs, func() (int, error) { return 40123, nil })
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`hostIP: "127.0.0.1"`,
		`hostPort: "40123"`,
		"- port: 127.0.0.1:80:80",
		"- port: 127.0.0.1:8443:443",
		"- port: 172.17.0.1:80:80",
		"- port: 172.17.0.1:8080:80",
		"- port: 172.17.0.1:443:443",
		"- port: 172.17.0.1:8443:443",
		"- port: 172.17.0.1:40123:6443\n    nodeFilters:\n      - server:0:direct",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("k3d config missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "{{BIND_") {
		t.Errorf("unreplaced bind placeholder:\n%s", out)
	}

	single, err := applyBindAddresses(embed.K3dConfig, addrs[:1], func() (int, error) {
		t.Fatal("single address must not pick an API port")
		return 0, nil
	})
	if err != nil || strings.Contains(single, "hostPort:") {
		t.Fatalf("single address: err=%v, hostPort pinned:\n%s", err, single)
	}
}

func TestRewriteConflictingPorts_FallbackOnEveryBindAddress(t *testing.T) {
	addrs, err := resolveBindAddresses("127.0.0.1,172.17.0.1")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := applyBindAddresses(embed.K3dConfig, addrs, func() (int, error) { return 40123, nil })
	if err != nil {
		t.Fatal(err)
	}
	busy := map[int]bool{80: true, 8080: true}
	out := rewriteConflictingPorts(cfg, ui.New(false),
		func(p int) bool { return !busy[p] },
		func() (int, error) { return 40999, nil },
		map[int]bool{})
	for _, want := range []string{
		"- port: 127.0.0.1:40999:80",
		"- port: 172.17.0.1:40999:80",
		"- port: 172.17.0.1:443:443",
		"- port: 172.17.0.1:40123:6443\n    nodeFilters:\n      - server:0:direct",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q after fallback:\n%s", want, out)
		}
	}
	if strings.Contains(out, ":8080:80") {
		t.Errorf("busy 8080 mapping kept:\n%s", out)
	}
}

func TestK3dBackendInit_CustomAndInvalidBindAddress(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{
		ConfigDir: tmpDir,
		DataDir:   filepath.Join(tmpDir, "data"),
	}
	u := ui.New(false)

	bad := &K3dBackend{BindAddress: "not-an-ip"}
	if err := bad.Init(cfg, u, "test-stack", true); err == nil {
		t.Fatal("expected error for non-IP bind address")
	}

	custom := &K3dBackend{BindAddress: "172.17.0.1"}
	if err := custom.Init(cfg, u, "test-stack", true); err != nil {
		t.Fatalf("Init with 172.17.0.1: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(tmpDir, k3dConfigFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `hostIP: "172.17.0.1"`) {
		t.Fatalf("expected custom hostIP in k3d.yaml:\n%s", string(data))
	}
}

func TestK3sBackendInit(t *testing.T) {
	tmpDir := t.TempDir()
	cfg := &config.Config{
		ConfigDir: tmpDir,
		DataDir:   filepath.Join(tmpDir, "data"),
	}

	b := &K3sBackend{}

	u := ui.New(false)
	if err := b.Init(cfg, u, "my-cluster", false); err != nil {
		t.Fatalf("K3sBackend.Init() error: %v", err)
	}

	// Verify config file was written
	configPath := filepath.Join(tmpDir, k3sConfigFile)

	data, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatalf("Failed to read generated config: %v", err)
	}

	content := string(data)

	// Verify placeholders were replaced
	if strings.Contains(content, "{{STACK_ID}}") {
		t.Error("Config still contains {{STACK_ID}} placeholder")
	}

	if strings.Contains(content, "{{DATA_DIR}}") {
		t.Error("Config still contains {{DATA_DIR}} placeholder")
	}

	// Verify actual values are present
	if !strings.Contains(content, "my-cluster") {
		t.Error("Config does not contain stack ID 'my-cluster'")
	}

	// Verify data-dir uses absolute path
	absDataDir, _ := filepath.Abs(filepath.Join(tmpDir, "data"))

	expectedDataDir := absDataDir + "/k3s"
	if !strings.Contains(content, expectedDataDir) {
		t.Errorf("Config does not contain absolute data-dir %q", expectedDataDir)
	}
}

func TestDetectExistingBackend(t *testing.T) {
	t.Run("returns saved backend name", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		if err := SaveBackend(cfg, "k3s"); err != nil {
			t.Fatalf("SaveBackend() error: %v", err)
		}

		got := DetectExistingBackend(cfg)
		if got != "k3s" {
			t.Errorf("DetectExistingBackend() = %q, want %q", got, "k3s")
		}
	})

	t.Run("returns empty when no file exists", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		got := DetectExistingBackend(cfg)
		if got != "" {
			t.Errorf("DetectExistingBackend() = %q, want empty string", got)
		}
	})

	t.Run("returns empty for corrupted file", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		path := filepath.Join(tmpDir, stackBackendFile)
		os.WriteFile(path, []byte("docker-swarm"), 0o644)

		got := DetectExistingBackend(cfg)
		if got != "" {
			t.Errorf("DetectExistingBackend() = %q, want empty string for invalid backend", got)
		}
	})
}

func TestCleanupStaleBackendConfigs(t *testing.T) {
	t.Run("cleans k3d files when switching from k3d", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		// Create k3d config file
		k3dPath := filepath.Join(tmpDir, k3dConfigFile)
		os.WriteFile(k3dPath, []byte("k3d config"), 0o644)

		cleanupStaleBackendConfigs(cfg, BackendK3d)

		if _, err := os.Stat(k3dPath); !os.IsNotExist(err) {
			t.Error("k3d.yaml should be removed after cleanup")
		}
	})

	t.Run("cleans k3s files when switching from k3s", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		// Create k3s files
		for _, f := range []string{k3sConfigFile, k3sPidFile, k3sLogFile} {
			os.WriteFile(filepath.Join(tmpDir, f), []byte("data"), 0o644)
		}

		cleanupStaleBackendConfigs(cfg, BackendK3s)

		for _, f := range []string{k3sConfigFile, k3sPidFile, k3sLogFile} {
			if _, err := os.Stat(filepath.Join(tmpDir, f)); !os.IsNotExist(err) {
				t.Errorf("%s should be removed after cleanup", f)
			}
		}
	})

	t.Run("no-op for same backend", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		// Create k3s config but clean up k3d (should not touch k3s files)
		k3sPath := filepath.Join(tmpDir, k3sConfigFile)
		os.WriteFile(k3sPath, []byte("k3s config"), 0o644)

		cleanupStaleBackendConfigs(cfg, BackendK3d)

		if _, err := os.Stat(k3sPath); os.IsNotExist(err) {
			t.Error("k3s-config.yaml should NOT be removed when cleaning k3d")
		}
	})
}

func TestOllamaHostForBackend(t *testing.T) {
	t.Run("k3s returns localhost", func(t *testing.T) {
		got := stackdefaults.OllamaHostForBackend(BackendK3s)
		if got != "127.0.0.1" {
			t.Errorf("stackdefaults.OllamaHostForBackend(k3s) = %q, want %q", got, "127.0.0.1")
		}
	})

	t.Run("k3d returns docker host", func(t *testing.T) {
		got := stackdefaults.OllamaHostForBackend(BackendK3d)
		// On macOS: host.docker.internal, on Linux: host.k3d.internal
		if got != "host.docker.internal" && got != "host.k3d.internal" {
			t.Errorf("stackdefaults.OllamaHostForBackend(k3d) = %q, want docker host", got)
		}
	})
}

func TestGetStackID(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    string
	}{
		{name: "simple id", content: "happy-panda", want: "happy-panda"},
		{name: "with trailing newline", content: "happy-panda\n", want: "happy-panda"},
		{name: "with whitespace", content: "  happy-panda  \n", want: "happy-panda"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tmpDir := t.TempDir()
			cfg := &config.Config{ConfigDir: tmpDir}

			path := filepath.Join(tmpDir, stackIDFile)
			if err := os.WriteFile(path, []byte(tt.content), 0o644); err != nil {
				t.Fatalf("WriteFile error: %v", err)
			}

			got := getStackID(cfg)
			if got != tt.want {
				t.Errorf("getStackID() = %q, want %q", got, tt.want)
			}
		})
	}

	t.Run("missing file returns empty", func(t *testing.T) {
		tmpDir := t.TempDir()
		cfg := &config.Config{ConfigDir: tmpDir}

		got := getStackID(cfg)
		if got != "" {
			t.Errorf("getStackID() with no file = %q, want empty string", got)
		}
	})
}
