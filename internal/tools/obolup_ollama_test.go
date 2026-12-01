package tools

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

// obolupPath returns the absolute path of obolup.sh.
func obolupPath(t *testing.T) string {
	t.Helper()

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}

	return filepath.Join(filepath.Dir(thisFile), "..", "..", "obolup.sh")
}

// runObolup sources obolup.sh without running the installer
// (OBOLUP_SOURCE_ONLY=1) and runs script. stubs are executables put first on
// PATH (name -> shell body). It returns combined output and the exit code.
func runObolup(t *testing.T, script string, stubs map[string]string, env ...string) (string, int) {
	t.Helper()

	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not available")
	}

	stubDir := t.TempDir()
	for name, body := range stubs {
		if err := os.WriteFile(filepath.Join(stubDir, name), []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	cmd := exec.Command(bash, "-c", `OBOLUP_SOURCE_ONLY=1 source "$OBOLUP"`+"\n"+script)
	cmd.Env = append([]string{
		"OBOLUP=" + obolupPath(t),
		"PATH=" + stubDir + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + t.TempDir(),
		"OBOL_NONINTERACTIVE=true",
	}, env...)

	out, err := cmd.CombinedOutput()

	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatalf("run bash: %v", err)
		}

		code = exitErr.ExitCode()
	}

	return string(out), code
}

func obolupVar(t *testing.T, script, name string) string {
	t.Helper()

	m := regexp.MustCompile(`(?m)^readonly ` + name + `="([^"]*)"$`).FindStringSubmatch(script)
	if m == nil {
		t.Fatalf("obolup.sh: %s not found", name)
	}

	return m[1]
}

// TestObolupOllamaPins: Renovate bumps OLLAMA_VERSION only (the regex
// manager reads the line after a "# renovate:" comment). The sha256 pins
// record the version they belong to, so a version-only bump fails here until
// they are updated from the release's sha256sum.txt.
func TestObolupOllamaPins(t *testing.T) {
	script := readObolup(t)

	if !regexp.MustCompile(`# renovate: datasource=github-releases depName=ollama/ollama\nreadonly OLLAMA_VERSION="[^"]+"`).MatchString(script) {
		t.Error("OLLAMA_VERSION must directly follow its renovate comment")
	}

	version := obolupVar(t, script, "OLLAMA_VERSION")
	if got := obolupVar(t, script, "OLLAMA_SHA256_VERSION"); got != version {
		t.Errorf("OLLAMA_SHA256_VERSION=%s but OLLAMA_VERSION=%s: update every OLLAMA_SHA256_* from "+
			"https://github.com/ollama/ollama/releases/download/v%s/sha256sum.txt, then OLLAMA_SHA256_VERSION",
			got, version, version)
	}

	hexRE := regexp.MustCompile(`^[0-9a-f]{64}$`)
	seen := map[string]string{}

	for _, name := range []string{"OLLAMA_SHA256_LINUX_AMD64", "OLLAMA_SHA256_LINUX_ARM64", "OLLAMA_SHA256_LINUX_AMD64_ROCM", "OLLAMA_SHA256_DARWIN"} {
		v := obolupVar(t, script, name)
		if !hexRE.MatchString(v) {
			t.Errorf("%s=%q is not a sha256", name, v)
		}

		if other, dup := seen[v]; dup {
			t.Errorf("%s and %s have the same sha256", name, other)
		}

		seen[v] = name

		// Each asset name must map to its own pin.
		if !regexp.MustCompile(`\) echo "\$` + name + `" ;;`).MatchString(script) {
			t.Errorf("ollama_asset_sha256 does not use %s", name)
		}
	}
}

// TestObolupOllamaInstallerIsOurs: obolup.sh never runs Ollama's own
// install.sh, installs GPU drivers or packages, or changes groups.
func TestObolupOllamaInstallerIsOurs(t *testing.T) {
	script := readObolup(t)

	for _, needle := range []string{"ollama.com/install.sh", "OLLAMA_INSTALL_URL", "install.sh | sh"} {
		if strings.Contains(script, needle) {
			t.Errorf("obolup.sh contains %q", needle)
		}
	}

	forbidden := []*regexp.Regexp{
		regexp.MustCompile(`apt-get|apt |dnf |yum |pacman |zypper `),
		regexp.MustCompile(`(?i)cuda|nouveau|dkms|initramfs`),
		regexp.MustCompile(`(^|[\s;&|(])modprobe\s`),
		regexp.MustCompile(`usermod|gpasswd|dpkg -i`),
		regexp.MustCompile(`sources\.list`),
	}

	checked := 0

	for _, f := range shellFuncs(script) {
		// The driver hint looks for (and only names) what Ollama's
		// installer added; TestObolupOllamaDriverHintReadOnly covers it.
		if !strings.Contains(f.name, "ollama") || f.name == "ollama_driver_hint" {
			continue
		}

		checked++

		for _, l := range codeLines(f.body) {
			for _, re := range forbidden {
				if re.MatchString(l) {
					t.Errorf("%s (line %d+): %q matches %s", f.name, f.start, strings.TrimSpace(l), re)
				}
			}
		}
	}

	if checked < 10 {
		t.Errorf("only %d Ollama functions found in obolup.sh", checked)
	}

	// usermod would change the invoking user's groups (Ollama's installer
	// adds them to the ollama group).
	for _, f := range shellFuncs(script) {
		for _, l := range codeLines(f.body) {
			if strings.Contains(l, "usermod") {
				t.Errorf("%s: %q", f.name, strings.TrimSpace(l))
			}
		}
	}
}

// TestObolupOllamaDriverHintReadOnly: the driver hint only looks.
func TestObolupOllamaDriverHintReadOnly(t *testing.T) {
	for _, f := range shellFuncs(readObolup(t)) {
		if f.name != "ollama_driver_hint" {
			continue
		}

		for _, l := range codeLines(f.body) {
			for _, bad := range []string{"ollama_root", "sudo", "rm ", "apt-get", "dpkg -P", "dpkg -r", "> ", ">>"} {
				if strings.Contains(l, bad) {
					t.Errorf("ollama_driver_hint must be read-only, found %q in %q", bad, strings.TrimSpace(l))
				}
			}
		}

		return
	}

	t.Fatal("obolup.sh: ollama_driver_hint not found")
}

func TestObolupOllamaUnit(t *testing.T) {
	out, code := runObolup(t, `ollama_unit_content /usr/local 172.17.0.1 /usr/share/ollama "render video" ""`, nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}

	lines := strings.Split(strings.TrimSpace(out), "\n")
	if !strings.HasPrefix(lines[0], "# Managed by obolup.sh (obol-stack).") {
		t.Errorf("first line must be the marker, got %q", lines[0])
	}

	has := map[string]bool{}
	for _, l := range lines {
		has[strings.TrimSpace(l)] = true
	}

	for _, want := range []string{
		"ExecStart=/usr/local/bin/ollama serve",
		"User=ollama",
		`Environment="OLLAMA_HOST=172.17.0.1:11434"`,
		`Environment="OLLAMA_FLASH_ATTENTION=1"`,
		`Environment="OLLAMA_KV_CACHE_TYPE=q8_0"`,
		"After=network-online.target docker.service",
		"StartLimitIntervalSec=0",
		"Restart=always",
		"NoNewPrivileges=yes",
		"ProtectSystem=strict",
		"ReadWritePaths=/usr/share/ollama",
		"ProtectHome=yes",
		"PrivateTmp=yes",
		"SupplementaryGroups=render video",
		"CapabilityBoundingSet=",
	} {
		if !has[want] {
			t.Errorf("unit lacks %q", want)
		}
	}

	for _, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "#") {
			continue
		}

		for _, bad := range []string{
			"PATH=",          // no user PATH baked in
			"Requires=",      // Ollama must not fail with Docker absent
			"BindsTo=",       //
			"Wants=docker",   // nor start Docker
			"PrivateDevices", // GPUs need /dev
			"DeviceAllow",    //
			"DevicePolicy",   //
			"ProtectClock",   // implies a DeviceAllow= list
			"0.0.0.0",
		} {
			if strings.Contains(l, bad) {
				t.Errorf("unit must not contain %q: %q", bad, l)
			}
		}
	}

	// A home under /home stays reachable; no bind and no groups leave the
	// lines out.
	out, code = runObolup(t, `ollama_unit_content /opt/o "" /home/ollama "" /usr/bin/nvidia-modprobe`, nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}

	for _, want := range []string{"ProtectHome=read-only", "ReadWritePaths=/home/ollama", "ExecStart=/opt/o/bin/ollama serve", "ExecStartPre=-+/usr/bin/nvidia-modprobe -u -c=0"} {
		if !strings.Contains(out, want+"\n") {
			t.Errorf("unit lacks %q:\n%s", want, out)
		}
	}

	for _, bad := range []string{"OLLAMA_HOST=", "SupplementaryGroups", "OLLAMA_NUM_PARALLEL", "OLLAMA_MAX_LOADED_MODELS", "OLLAMA_KEEP_ALIVE"} {
		if strings.Contains(out, bad) {
			t.Errorf("unit must not contain %q without a value:\n%s", bad, out)
		}
	}
}

func TestObolupOllamaDockerBridgeIP(t *testing.T) {
	cases := []struct {
		name   string
		docker string
		ip     string
		want   string
	}{
		{"default bridge", `echo "172.17.0.1 "`, `exit 1`, "172.17.0.1"},
		{"custom bip with IPv6", `echo "fd00:dead::1 10.200.0.1 "`, `exit 1`, "10.200.0.1"},
		{"docker fails, docker0 address", `exit 1`, `echo "5: docker0    inet 192.168.240.1/20 brd 192.168.255.255 scope global docker0"`, "192.168.240.1"},
		{"nothing found", `exit 1`, `exit 1`, "172.17.0.1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, code := runObolup(t, `ollama_docker_bridge_ip`, map[string]string{"docker": tc.docker, "ip": tc.ip})
			if code != 0 || strings.TrimSpace(out) != tc.want {
				t.Errorf("got %q (exit %d), want %q", out, code, tc.want)
			}
		})
	}
}

func TestObolupOllamaVersionOf(t *testing.T) {
	cases := map[string]string{
		"no server":        `echo "Warning: could not connect to a running Ollama instance" >&2; echo "Warning: client version is 0.40.17" >&2`,
		"older server":     `echo "ollama version is 0.39.0"; echo "Warning: client version is 0.40.17"`,
		"matching server":  `echo "ollama version is 0.40.17"`,
		"OLLAMA_HOST used": `[[ "$OLLAMA_HOST" == 127.0.0.1:9 ]] && echo "Warning: client version is 0.40.17"`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			out, _ := runObolup(t, `ollama_version_of fake-ollama`, map[string]string{"fake-ollama": body})
			if strings.TrimSpace(out) != "0.40.17" {
				t.Errorf("got %q", out)
			}
		})
	}
}

func TestObolupOllamaGPUReport(t *testing.T) {
	sysRoot := func(t *testing.T, vendor, class string, files ...string) string {
		t.Helper()

		root := t.TempDir()
		if vendor != "" {
			dev := filepath.Join(root, "sys/bus/pci/devices/0000:01:00.0")
			if err := os.MkdirAll(dev, 0o755); err != nil {
				t.Fatal(err)
			}

			for name, v := range map[string]string{"vendor": vendor, "class": class} {
				if err := os.WriteFile(filepath.Join(dev, name), []byte(v+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
		}

		for _, f := range files {
			p := filepath.Join(root, f)
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}

			if err := os.WriteFile(p, []byte("blacklist nouveau\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}

		return root
	}

	const script = `ollama_gpu_report "$ARCH"; echo "rocm=$OLLAMA_WANT_ROCM nvidia=$OLLAMA_NVIDIA_OK"`

	cases := []struct {
		name      string
		root      string
		arch      string
		smi       string
		want      []string
		dontWant  []string
		wantFlags string
	}{
		{"cpu only", sysRoot(t, "0x8086", "0x030000"), "amd64", "exit 1", []string{"GPU: CPU only"}, nil, "rocm=false nvidia=false"},
		{"nvidia working", sysRoot(t, "0x10de", "0x030000"), "amd64", "exit 0", []string{"NVIDIA GPU, driver working"}, nil, "rocm=false nvidia=true"},
		{
			"nvidia without driver", sysRoot(t, "0x10de", "0x030000"), "amd64", "exit 9",
			[]string{"NVIDIA GPU, no driver: running on CPU (guide: https://docs.ollama.com/gpu)"},
			[]string{"Found driver packages"},
			"rocm=false nvidia=false",
		},
		{
			"nvidia without driver, leftovers", sysRoot(t, "0x10de", "0x030000", "usr/share/keyrings/cuda-archive-keyring.gpg", "etc/modprobe.d/nvidia-graphics-drivers.conf"), "amd64", "exit 9",
			[]string{"no driver: running on CPU", "Found driver packages", "cuda-keyring", "nouveau blacklist", "apt-get purge"},
			nil, "rocm=false nvidia=false",
		},
		{"nvidia audio function only", sysRoot(t, "0x10de", "0x040300"), "amd64", "exit 9", []string{"GPU: CPU only"}, nil, "rocm=false nvidia=false"},
		{"amd with kfd", sysRoot(t, "0x1002", "0x030000", "dev/kfd"), "amd64", "exit 1", []string{"installing Ollama's ROCm libraries"}, nil, "rocm=true nvidia=false"},
		{"amd with kfd on arm64", sysRoot(t, "0x1002", "0x030000", "dev/kfd"), "arm64", "exit 1", []string{"no ROCm build for arm64"}, nil, "rocm=false nvidia=false"},
		{"amd without kfd", sysRoot(t, "0x1002", "0x038000"), "amd64", "exit 1", []string{"AMD GPU, no ROCm kernel driver"}, nil, "rocm=false nvidia=false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, code := runObolup(t, script, map[string]string{"nvidia-smi": tc.smi, "dpkg-query": "exit 1"},
				"OBOLUP_SYS_ROOT="+tc.root, "ARCH="+tc.arch)
			if code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}

			for _, w := range append(tc.want, tc.wantFlags) {
				if !strings.Contains(out, w) {
					t.Errorf("output lacks %q:\n%s", w, out)
				}
			}

			for _, w := range tc.dontWant {
				if strings.Contains(out, w) {
					t.Errorf("output contains %q:\n%s", w, out)
				}
			}
		})
	}
}

// fakeOllamaInstall creates <prefix>/bin/ollama and <prefix>/lib/ollama
// holding marker as their content.
func fakeOllamaInstall(t *testing.T, root, marker string) {
	t.Helper()

	for _, d := range []string{"bin", "lib/ollama"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(root, "bin/ollama"), []byte("#!/bin/sh\necho "+marker+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(root, "lib/ollama/libggml-base.so"), []byte(marker), 0o644); err != nil {
		t.Fatal(err)
	}
}

func assertOllamaInstall(t *testing.T, prefix, marker string) {
	t.Helper()

	lib, err := os.ReadFile(filepath.Join(prefix, "lib/ollama/libggml-base.so"))
	if err != nil || string(lib) != marker {
		t.Errorf("lib/ollama = %q (%v), want %q", lib, err, marker)
	}

	bin, err := os.ReadFile(filepath.Join(prefix, "bin/ollama"))
	if err != nil || !strings.Contains(string(bin), marker) {
		t.Errorf("bin/ollama = %q (%v), want %q", bin, err, marker)
	}

	for _, leftover := range []string{"lib/ollama.obolup-old", "lib/ollama.obolup-new", "bin/.ollama.obolup-new"} {
		if _, err := os.Stat(filepath.Join(prefix, leftover)); err == nil {
			t.Errorf("%s left behind", leftover)
		}
	}
}

func TestObolupOllamaSwap(t *testing.T) {
	t.Run("replaces the old install", func(t *testing.T) {
		prefix := t.TempDir()
		fakeOllamaInstall(t, prefix, "old")
		staging := filepath.Join(prefix, "lib/ollama.obolup-new")
		fakeOllamaInstall(t, staging, "new")

		out, code := runObolup(t, `ollama_swap_into_place "$STAGING"`, nil,
			"OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix, "STAGING="+staging)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}

		assertOllamaInstall(t, prefix, "new")
	})

	t.Run("fresh install", func(t *testing.T) {
		prefix := t.TempDir()
		staging := filepath.Join(prefix, "lib/ollama.obolup-new")
		fakeOllamaInstall(t, staging, "new")

		out, code := runObolup(t, `ollama_swap_into_place "$STAGING"`, nil,
			"OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix, "STAGING="+staging)
		if code != 0 {
			t.Fatalf("exit %d: %s", code, out)
		}

		assertOllamaInstall(t, prefix, "new")
	})

	t.Run("incomplete staging keeps the old install", func(t *testing.T) {
		prefix := t.TempDir()
		fakeOllamaInstall(t, prefix, "old")
		staging := filepath.Join(prefix, "lib/ollama.obolup-new")
		if err := os.MkdirAll(filepath.Join(staging, "bin"), 0o755); err != nil {
			t.Fatal(err)
		}

		out, code := runObolup(t, `ollama_swap_into_place "$STAGING"`, nil,
			"OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix, "STAGING="+staging)
		if code == 0 {
			t.Fatalf("swap of an incomplete staging dir succeeded: %s", out)
		}

		// Removing the staging dir is the caller's job
		// (ollama_install_linux_payload).
		if err := os.RemoveAll(staging); err != nil {
			t.Fatal(err)
		}

		assertOllamaInstall(t, prefix, "old")
	})
}

// TestObolupOllamaFailedDownloadKeepsOld: a failed or tampered download
// never touches the installed Ollama and leaves no partial file behind.
func TestObolupOllamaFailedDownloadKeepsOld(t *testing.T) {
	cases := []struct {
		name string
		curl string
		want int
	}{
		// curl -o <file> ... : write the -o argument.
		{"tampered", `while [[ $# -gt 0 ]]; do if [[ "$1" == -o ]]; then echo tampered >"$2"; fi; shift; done`, 2},
		{"network error", `exit 22`, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix := t.TempDir()
			fakeOllamaInstall(t, prefix, "old")
			home := t.TempDir()

			out, code := runObolup(t, `ollama_install_linux_payload amd64`, map[string]string{"curl": tc.curl},
				"OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix, "XDG_CACHE_HOME="+home)
			if code != tc.want {
				t.Fatalf("exit %d, want %d: %s", code, tc.want, out)
			}

			assertOllamaInstall(t, prefix, "old")

			entries, _ := os.ReadDir(filepath.Join(home, "obol/ollama"))
			for _, e := range entries {
				t.Errorf("download left %s behind", e.Name())
			}
		})
	}
}

// TestObolupOllamaFetchVerified: a download matching the pin is kept and
// reused by the next run without downloading again.
func TestObolupOllamaFetchVerified(t *testing.T) {
	sum := sha256.Sum256([]byte("good\n"))
	dir := t.TempDir()

	script := `ollama_asset_sha256() { echo "$WANT"; }
ollama_fetch_verified ollama-linux-amd64.tar.zst "$DIR"
ollama_fetch_verified ollama-linux-amd64.tar.zst "$DIR"`
	curl := `echo call >>"$DIR/curl-calls"; while [[ $# -gt 0 ]]; do if [[ "$1" == -o ]]; then echo good >"$2"; fi; shift; done`

	out, code := runObolup(t, script, map[string]string{"curl": curl}, "WANT="+hex.EncodeToString(sum[:]), "DIR="+dir)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}

	if got, _ := os.ReadFile(filepath.Join(dir, "ollama-linux-amd64.tar.zst")); string(got) != "good\n" {
		t.Errorf("asset = %q", got)
	}

	if calls, _ := os.ReadFile(filepath.Join(dir, "curl-calls")); strings.Count(string(calls), "call") != 1 {
		t.Errorf("curl ran %d times, want 1 (second run reuses the verified file)", strings.Count(string(calls), "call"))
	}

	if !strings.Contains(out, "Using the verified ollama-linux-amd64.tar.zst downloaded earlier") {
		t.Errorf("second run did not reuse the download:\n%s", out)
	}
}

// TestObolupSourceOnly: sourcing with OBOLUP_SOURCE_ONLY=1 must not run main.
func TestObolupSourceOnly(t *testing.T) {
	out, code := runObolup(t, `echo sourced`, nil)
	if code != 0 || strings.TrimSpace(out) != "sourced" {
		t.Fatalf("exit %d, output %q", code, out)
	}
}

// TestObolupOllamaPayloadEndToEnd runs the whole Linux payload step against a
// fake release (a plain tar standing in for the .tar.zst, with zstd stubbed to
// cat it): download, verify, extract, version check, stamp, swap.
func TestObolupOllamaPayloadEndToEnd(t *testing.T) {
	tarBin, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar not available")
	}

	src := t.TempDir()
	fakeOllamaInstall(t, src, "new")
	// The new binary must report the pinned version.
	version := obolupVar(t, readObolup(t), "OLLAMA_VERSION")
	if err := os.WriteFile(filepath.Join(src, "bin/ollama"), []byte("#!/bin/sh\necho \"Warning: client version is "+version+"\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	archive := filepath.Join(t.TempDir(), "release.tar")
	if out, err := exec.Command(tarBin, "-cf", archive, "-C", src, "bin", "lib").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}

	raw, err := os.ReadFile(archive)
	if err != nil {
		t.Fatal(err)
	}

	sum := sha256.Sum256(raw)
	prefix := t.TempDir()
	fakeOllamaInstall(t, prefix, "old")
	cache := t.TempDir()

	stubs := map[string]string{
		"curl": `while [[ $# -gt 0 ]]; do if [[ "$1" == -o ]]; then cp "$ARCHIVE" "$2"; fi; shift; done`,
		"zstd": `cat "${@: -1}"`,
	}
	script := `ollama_asset_sha256() { echo "$WANT"; }
ollama_install_linux_payload amd64`

	out, code := runObolup(t, script, stubs, "OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix,
		"XDG_CACHE_HOME="+cache, "ARCHIVE="+archive, "WANT="+hex.EncodeToString(sum[:]))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}

	lib, err := os.ReadFile(filepath.Join(prefix, "lib/ollama/libggml-base.so"))
	if err != nil || string(lib) != "new" {
		t.Errorf("lib/ollama not replaced: %q %v", lib, err)
	}

	stamp, err := os.ReadFile(filepath.Join(prefix, "lib/ollama/.obolup-install"))
	if err != nil || !strings.Contains(string(stamp), "version="+version+"\n") || !strings.Contains(string(stamp), "bundles=base\n") {
		t.Errorf("stamp = %q (%v)", stamp, err)
	}

	for _, leftover := range []string{"lib/ollama.obolup-old", "lib/ollama.obolup-new", "bin/.ollama.obolup-new"} {
		if _, err := os.Stat(filepath.Join(prefix, leftover)); err == nil {
			t.Errorf("%s left behind", leftover)
		}
	}

	if entries, _ := os.ReadDir(filepath.Join(cache, "obol/ollama")); len(entries) != 0 {
		t.Errorf("download not cleaned up: %v", entries)
	}

	// A binary reporting another version is refused and the install kept.
	fakeOllamaInstall(t, prefix, "old")
	if err := os.WriteFile(filepath.Join(src, "bin/ollama"), []byte("#!/bin/sh\necho \"Warning: client version is 0.0.1\"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	if out, err := exec.Command(tarBin, "-cf", archive, "-C", src, "bin", "lib").CombinedOutput(); err != nil {
		t.Fatalf("tar: %v: %s", err, out)
	}

	raw, _ = os.ReadFile(archive)
	sum = sha256.Sum256(raw)

	out, code = runObolup(t, script, stubs, "OBOLUP_OLLAMA_ROOT=direct", "OBOL_OLLAMA_PREFIX="+prefix,
		"XDG_CACHE_HOME="+cache, "ARCHIVE="+archive, "WANT="+hex.EncodeToString(sum[:]))
	if code == 0 {
		t.Fatalf("wrong-version payload installed: %s", out)
	}

	assertOllamaInstall(t, prefix, "old")
}

// TestObolupOllamaUnitModelsDir: an OLLAMA_MODELS set in a drop-in stays
// writable under the sandbox, also under /home.
func TestObolupOllamaUnitModelsDir(t *testing.T) {
	out, code := runObolup(t, `ollama_unit_content /usr/local 172.17.0.1 /usr/share/ollama "" "" /home/me/models`, nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}

	for _, want := range []string{"ReadWritePaths=/usr/share/ollama /home/me/models\n", "ProtectHome=read-only\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("unit lacks %q:\n%s", want, out)
		}
	}
}

// TestObolupOllamaUnitKind: only Ollama's untouched install.sh unit counts as
// replaceable; one with settings added by hand is left alone.
func TestObolupOllamaUnitKind(t *testing.T) {
	dir := t.TempDir()
	upstream := "[Unit]\nDescription=Ollama Service\nAfter=network-online.target\n\n[Service]\n" +
		"ExecStart=/usr/local/bin/ollama serve\nUser=ollama\nGroup=ollama\nRestart=always\nRestartSec=3\n" +
		"Environment=\"PATH=/home/me/bin:/usr/bin\"\n\n[Install]\nWantedBy=default.target\n"

	units := map[string]string{
		"upstream":   upstream,
		"customised": strings.Replace(upstream, "Restart=always", "Restart=always\nEnvironment=\"OLLAMA_MODELS=/data/models\"", 1),
		"ours":       "# Managed by obolup.sh (obol-stack). x\n[Service]\n",
		"foreign":    "[Service]\nExecStart=/opt/ollama serve\n",
	}
	want := map[string]string{"upstream": "upstream", "customised": "other", "ours": "ours", "foreign": "other", "missing": "none"}

	for name, content := range units {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	for name, kind := range want {
		out, code := runObolup(t, `ollama_unit_kind "$DIR/$NAME"`, nil, "DIR="+dir, "NAME="+name)
		if code != 0 || strings.TrimSpace(out) != kind {
			t.Errorf("%s: got %q (exit %d), want %q", name, out, code, kind)
		}
	}
}

// TestObolupOllamaBareCallMissingStamp: install_ollama called bare (not in
// a || context, so set -e applies) must survive an Ollama install without
// obolup's stamp (installed from ollama.com). Service, sudo and network
// steps are stubbed out.
func TestObolupOllamaBareCallMissingStamp(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("install_ollama takes the Linux path only on Linux")
	}

	prefix := t.TempDir()
	fakeOllamaInstall(t, prefix, "old") // no stamp in lib/ollama

	script := `
ollama_choose_bind() { OLLAMA_BIND=""; }
ollama_gpu_report() { :; }
ollama_version_of() { echo "$OLLAMA_VERSION"; }
sudo_available() { return 1; }
install_ollama
echo "SURVIVED installed=[$(ollama_stamp_field version)] free=[$(ollama_free_mb /nonexistent-obolup-test)]"
`

	out, code := runObolup(t, script, nil, "OBOL_OLLAMA_PREFIX="+prefix)
	if code != 0 || !strings.Contains(out, "SURVIVED installed=[]") {
		t.Fatalf("exit %d, output:\n%s", code, out)
	}

	if !strings.Contains(out, "is up to date") {
		t.Errorf("version not read from the binary:\n%s", out)
	}
}

// TestObolupOllamaEnvReminder: with no terminal to ask, the OLLAMA_HOST
// line isn't added to the profile, and the end-of-run summary repeats it
// and says why; nothing is printed once the shell already has it.
func TestObolupOllamaEnvReminder(t *testing.T) {
	script := `
OLLAMA_BIND=172.17.0.1
ollama_configure_shell_env >/dev/null
echo "--- summary"
for _ in 1 2; do print_ollama_env_reminder; done # prints once (also called on main's failure paths)
`

	out, code := runObolup(t, script, nil, "SHELL=/bin/bash")
	if code != 0 {
		t.Fatalf("exit %d:\n%s", code, out)
	}

	_, summary, ok := strings.Cut(out, "--- summary")
	if !ok {
		t.Fatalf("no summary marker:\n%s", out)
	}

	if n := strings.Count(summary, "a bare 'ollama' command"); n != 1 {
		t.Errorf("reminder printed %d times:\n%s", n, summary)
	}

	for _, want := range []string{"a bare 'ollama' command", "export OLLAMA_HOST=172.17.0.1:11434", "could not ask (no terminal)", ".bashrc"} {
		if !strings.Contains(summary, want) {
			t.Errorf("summary missing %q:\n%s", want, summary)
		}
	}

	out, _ = runObolup(t, script, nil, "SHELL=/bin/bash", "OLLAMA_HOST=172.17.0.1:11434")
	if _, summary, _ := strings.Cut(out, "--- summary"); strings.Contains(summary, "OLLAMA_HOST") {
		t.Errorf("reminder printed although OLLAMA_HOST is set:\n%s", summary)
	}
}
