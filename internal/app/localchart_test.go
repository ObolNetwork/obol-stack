package app

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// writeChartDir creates a chart directory (Chart.yaml + optional
// values-examples/obol-stack.yaml) and returns its path.
func writeChartDir(t *testing.T, dir, name, version, example string) string {
	t.Helper()

	if err := os.MkdirAll(filepath.Join(dir, "values-examples"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("apiVersion: v2\nname: "+name+"\nversion: "+version+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if example != "" {
		if err := os.WriteFile(filepath.Join(dir, "values-examples", "obol-stack.yaml"), []byte(example), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

type tarEntry struct {
	name     string
	body     string
	typeflag byte // 0 = regular file
	link     string
}

func writeTgz(t *testing.T, path string, entries []tarEntry) string {
	t.Helper()

	var buf bytes.Buffer

	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)

	for _, e := range entries {
		typ := e.typeflag
		if typ == 0 {
			typ = tar.TypeReg
		}

		hdr := &tar.Header{Name: e.name, Mode: 0o644, Typeflag: typ, Linkname: e.link}
		if typ == tar.TypeReg {
			hdr.Size = int64(len(e.body))
		}

		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}

		if typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}

	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}

	return path
}

func TestIsLocalChartRef(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)

	if err := os.WriteFile("dv-pod-0.24.0.tgz", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	writeChartDir(t, filepath.Join(dir, "charts", "dv-pod"), "dv-pod", "0.24.0", "")

	cases := map[string]bool{
		"./charts/dv-pod":                   true,
		"../dv-pod":                         true,
		"/abs/dv-pod":                       true,
		"~/dv-pod":                          true,
		".":                                 true,
		"./missing":                         true, // a path, even when missing: an error, never a repo lookup
		"dv-pod-0.24.0.tgz":                 true, // exists
		"missing-1.0.0.tgz":                 false,
		"charts/dv-pod":                     false, // looks like repo/chart: stays repo/chart
		"obol/dv-pod":                       false,
		"obol/dv-pod@0.24.0":                false,
		"https://x/charts/redis-19.0.0.tgz": false,
		"oci://registry/charts/redis":       false,
	}
	for ref, want := range cases {
		if got := isLocalChartRef(ref); got != want {
			t.Errorf("isLocalChartRef(%q) = %v, want %v", ref, got, want)
		}
	}
}

func TestLoadLocalChart_Directory(t *testing.T) {
	base := t.TempDir()
	chartDir := writeChartDir(t, filepath.Join(base, "renamed-copy"), "dv-pod", "0.24.1", "network: hoodi\n")

	link := filepath.Join(base, "link")
	if err := os.Symlink(chartDir, link); err != nil {
		t.Fatal(err)
	}

	lc, err := loadLocalChart(link)
	if err != nil {
		t.Fatal(err)
	}

	realResolved, _ := filepath.EvalSymlinks(chartDir)
	if lc.Name != "dv-pod" || lc.Version != "0.24.1" || lc.Path != realResolved || lc.Archive {
		t.Errorf("loadLocalChart = %+v", lc)
	}

	if string(lc.exampleValues) != "network: hoodi\n" {
		t.Errorf("example values = %q", lc.exampleValues)
	}
}

func TestLoadLocalChart_ExampleSymlinkOutsideChartIgnored(t *testing.T) {
	base := t.TempDir()
	chart := writeChartDir(t, filepath.Join(base, "chart"), "redis", "1.0.0", "")

	secret := filepath.Join(base, "secret.yaml")
	if err := os.WriteFile(secret, []byte("token: hunter2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(secret, filepath.Join(chart, "values-examples", "obol-stack.yaml")); err != nil {
		t.Fatal(err)
	}

	lc, err := loadLocalChart(chart)
	if err != nil {
		t.Fatal(err)
	}

	if lc.exampleValues != nil {
		t.Errorf("followed a symlink out of the chart: %q", lc.exampleValues)
	}

	// Chart.yaml itself pointing outside is refused.
	outside := writeChartDir(t, filepath.Join(base, "other"), "x", "1.0.0", "")
	chart2 := filepath.Join(base, "chart2")
	_ = os.MkdirAll(chart2, 0o755)

	if err := os.Symlink(filepath.Join(outside, "Chart.yaml"), filepath.Join(chart2, "Chart.yaml")); err != nil {
		t.Fatal(err)
	}

	if _, err := loadLocalChart(chart2); err == nil || !strings.Contains(err.Error(), "outside") {
		t.Errorf("Chart.yaml symlink out of the chart accepted: %v", err)
	}
}

func TestLoadLocalChart_Rejects(t *testing.T) {
	base := t.TempDir()

	if _, err := loadLocalChart(filepath.Join(base, "gone")); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("missing path: %v", err)
	}

	empty := filepath.Join(base, "empty")
	_ = os.MkdirAll(empty, 0o755)

	if _, err := loadLocalChart(empty); err == nil || !strings.Contains(err.Error(), "no Chart.yaml") {
		t.Errorf("dir without Chart.yaml: %v", err)
	}

	noVersion := filepath.Join(base, "nover")
	_ = os.MkdirAll(noVersion, 0o755)
	_ = os.WriteFile(filepath.Join(noVersion, "Chart.yaml"), []byte("name: x\n"), 0o600)

	if _, err := loadLocalChart(noVersion); err == nil {
		t.Error("Chart.yaml without version accepted")
	}

	for i, chartYAML := range []string{
		"name: ../../evil\nversion: 1.0.0\n",
		"name: ..\nversion: 1.0.0\n",
		"name: a/b\nversion: 1.0.0\n",
		"name: \"x\\nreleases: []\"\nversion: 1.0.0\n",
		"name: x\nversion: \"1.0.0\\n# y\"\n",
		"name: x\nversion: latest\n",
	} {
		d := filepath.Join(base, "bad"+itoa(i))
		_ = os.MkdirAll(d, 0o755)
		_ = os.WriteFile(filepath.Join(d, "Chart.yaml"), []byte(chartYAML), 0o600)

		if _, err := loadLocalChart(d); err == nil || !strings.Contains(err.Error(), "invalid") {
			t.Errorf("Chart.yaml %q accepted: %v", chartYAML, err)
		}
	}

	plain := filepath.Join(base, "values.yaml")
	_ = os.WriteFile(plain, []byte("a: 1\n"), 0o600)

	if _, err := loadLocalChart(plain); err == nil || !strings.Contains(err.Error(), "not a chart") {
		t.Errorf("plain file: %v", err)
	}
}

func TestLoadLocalChart_Archive(t *testing.T) {
	base := t.TempDir()
	good := writeTgz(t, filepath.Join(base, "anything.tgz"), []tarEntry{
		{name: "dv-pod/Chart.yaml", body: "name: dv-pod\nversion: 0.24.0\n"},
		{name: "dv-pod/values.yaml", body: "a: 1\n"},
		{name: "dv-pod/values-examples/obol-stack.yaml", body: "network: hoodi\n"},
		{name: "dv-pod/templates/x.yaml", body: "kind: ConfigMap\n"},
	})

	lc, err := loadLocalChart(good)
	if err != nil {
		t.Fatal(err)
	}

	if lc.Name != "dv-pod" || lc.Version != "0.24.0" || !lc.Archive || string(lc.exampleValues) != "network: hoodi\n" {
		t.Errorf("loadLocalChart(tgz) = %+v (example %q)", lc, lc.exampleValues)
	}

	bad := map[string][]tarEntry{
		"tar slip": {
			{name: "dv-pod/Chart.yaml", body: "name: dv-pod\nversion: 1.0.0\n"},
			{name: "dv-pod/../../evil.sh", body: "x"},
		},
		"absolute": {
			{name: "/etc/cron.d/evil", body: "x"},
			{name: "dv-pod/Chart.yaml", body: "name: dv-pod\nversion: 1.0.0\n"},
		},
		"two top dirs": {
			{name: "dv-pod/Chart.yaml", body: "name: dv-pod\nversion: 1.0.0\n"},
			{name: "other/x", body: "x"},
		},
		"symlink entry": {
			{name: "dv-pod/Chart.yaml", body: "name: dv-pod\nversion: 1.0.0\n"},
			{name: "dv-pod/values-examples/obol-stack.yaml", typeflag: tar.TypeSymlink, link: "/etc/passwd"},
		},
		"no Chart.yaml": {
			{name: "dv-pod/values.yaml", body: "a: 1\n"},
		},
	}
	for name, entries := range bad {
		p := writeTgz(t, filepath.Join(base, strings.ReplaceAll(name, " ", "-")+".tgz"), entries)
		if _, err := loadLocalChart(p); err == nil {
			t.Errorf("%s: archive accepted", name)
		}
	}

	notGzip := filepath.Join(base, "fake.tgz")
	_ = os.WriteFile(notGzip, []byte("not gzip"), 0o600)

	if _, err := loadLocalChart(notGzip); err == nil {
		t.Error("non-gzip .tgz accepted")
	}
}

// localInstallFake fails on any helm call that would fetch a chart.
func localInstallFake(t *testing.T) fakeHandler {
	t.Helper()

	return func(tool, args string, _ []string, _ []byte) (string, error) {
		if tool == "helm" && (strings.HasPrefix(args, "pull") || strings.HasPrefix(args, "show") || strings.HasPrefix(args, "repo")) {
			t.Errorf("local install fetched a chart: %s %s", tool, args)
		}

		return "", errors.New("unexpected call: " + tool + " " + args)
	}
}

func TestInstall_LocalDirectory(t *testing.T) {
	env := newTestEnv(t, false)
	noArtifactHub(t)
	useFakeTools(t, localInstallFake(t))

	// The directory name says nothing: the chart is dv-pod per Chart.yaml.
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "my-copy"), "dv-pod", "0.24.0", dvPodExample)
	t.Chdir(filepath.Dir(chartDir))

	if err := Install(env.cfg, env.u, "./my-copy", InstallOptions{ID: "test", Version: "0.24.1"}); err == nil ||
		!strings.Contains(err.Error(), "is 0.24.0, not 0.24.1") {
		t.Fatalf("--version mismatch: %v", err)
	}

	err := Install(env.cfg, env.u, "./my-copy", InstallOptions{ID: "test", Version: "0.24.0", Set: []string{"network=hoodi"}})
	if err != nil {
		t.Fatalf("Install: %v\n%s", err, env.stdout)
	}

	resolved, _ := filepath.EvalSymlinks(chartDir)
	dir := deploymentDirFor(env.cfg, "dv-pod", "test") // app name from Chart.yaml

	helmfile, err := os.ReadFile(filepath.Join(dir, "helmfile.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	var hf struct {
		Repositories []any `yaml:"repositories"`
		Releases     []struct {
			Name    string `yaml:"name"`
			Chart   string `yaml:"chart"`
			Version string `yaml:"version"`
		} `yaml:"releases"`
	}
	if err := yaml.Unmarshal(helmfile, &hf); err != nil {
		t.Fatal(err)
	}

	if len(hf.Repositories) != 0 || len(hf.Releases) != 1 || hf.Releases[0].Chart != resolved ||
		hf.Releases[0].Version != "" || hf.Releases[0].Name != "dv-pod-test" {
		t.Errorf("helmfile.yaml:\n%s", helmfile)
	}

	meta, err := loadAppMeta(dir, "dv-pod", "test")
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Local() || meta.ChartPath != resolved || meta.ChartName != "dv-pod" || meta.ValuesChartVersion != "0.24.0" {
		t.Errorf("meta = %+v", meta)
	}

	values, _ := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if !strings.Contains(string(values), "statusReaders") || !strings.Contains(string(values), "network: hoodi") {
		t.Errorf("values.yaml not seeded from the example + --set:\n%s", values)
	}

	if !strings.Contains(env.stdout.String(), "dv-pod 0.24.0 (local: "+resolved+")") {
		t.Errorf("install output does not name the local chart:\n%s", env.stdout)
	}
}

func TestInstall_LocalArchive(t *testing.T) {
	env := newTestEnv(t, false)
	noArtifactHub(t)
	useFakeTools(t, localInstallFake(t))

	tgz := writeTgz(t, filepath.Join(t.TempDir(), "redis-9.9.9.tgz"), []tarEntry{
		{name: "redis/Chart.yaml", body: "name: redis\nversion: 19.0.0\n"},
	})

	if err := Install(env.cfg, env.u, tgz, InstallOptions{ID: "a"}); err != nil {
		t.Fatalf("Install: %v\n%s", err, env.stdout)
	}

	info, err := ParseHelmfile(deploymentDirFor(env.cfg, "redis", "a"))
	if err != nil {
		t.Fatal(err)
	}

	resolved, _ := filepath.EvalSymlinks(tgz)
	if info.Chart != resolved || info.Version != "" {
		t.Errorf("helmfile chart = %q version = %q", info.Chart, info.Version)
	}
}

func TestInstall_LocalMissingPathIsAnError(t *testing.T) {
	env := newTestEnv(t, false)
	noArtifactHub(t)
	useFakeTools(t, localInstallFake(t))

	err := Install(env.cfg, env.u, "./nope", InstallOptions{ID: "a"})
	if err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("missing local path: %v", err)
	}
}

func TestInstall_RepoRefShadowedByLocalDirGetsHint(t *testing.T) {
	env := newTestEnv(t, false)
	useFakeTools(t, chartFake{version: "0.24.0"}.handle)

	orig := newArtifactHubResolver
	newArtifactHubResolver = func() func(string) (*ChartInfo, error) {
		return func(string) (*ChartInfo, error) { return nil, errors.New("chart not found on ArtifactHub") }
	}

	t.Cleanup(func() { newArtifactHubResolver = orig })

	dir := t.TempDir()
	writeChartDir(t, filepath.Join(dir, "charts", "dv-pod"), "dv-pod", "0.24.0", "")
	t.Chdir(dir)

	err := Install(env.cfg, env.u, "charts/dv-pod", InstallOptions{ID: "a"})
	if err == nil || !strings.Contains(err.Error(), "obol app install ./charts/dv-pod") {
		t.Fatalf("expected ./ hint, got %v", err)
	}
}

// writeLocalManaged writes a deployment synced at syncedRev from a local
// chart at chartPath.
func writeLocalManaged(t *testing.T, env *testEnv, chartPath string, syncedRev int) string {
	t.Helper()

	dir := env.writeDeployment(t, "dv-pod", "hoodi", map[string]string{
		"helmfile.yaml": "# Installed from: " + chartPath + "\n\nreleases:\n  - name: dv-pod-hoodi\n    namespace: dv-pod-hoodi\n" +
			"    createNamespace: true\n    chart: \"" + chartPath + "\"\n    values:\n      - values.yaml\n",
		"values.yaml": "network: hoodi\n",
	})

	if err := saveAppMeta(dir, &AppMeta{
		Release: "dv-pod-hoodi", Namespace: "dv-pod-hoodi", ChartName: "dv-pod", ChartRef: chartPath,
		ChartSource: ChartSourceLocal, ChartPath: chartPath,
		ValuesMode: ValuesModeOverrides, ValuesChartVersion: "0.24.0", SyncedRevision: syncedRev,
	}); err != nil {
		t.Fatal(err)
	}

	return dir
}

func TestSync_LocalChartShownAndMissingPathRefused(t *testing.T) {
	env := newTestEnv(t, true)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	writeLocalManaged(t, env, chartDir, 3)
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3, chart: "dv-pod-0.24.0"}).handle)

	if err := Sync(env.cfg, env.u, "dv-pod/hoodi"); err != nil {
		t.Fatalf("Sync: %v\n%s", err, env.stdout)
	}

	if !strings.Contains(env.stdout.String(), "dv-pod 0.24.0 (local: "+chartDir+")") {
		t.Errorf("sync output does not name the local chart:\n%s", env.stdout)
	}

	if err := os.RemoveAll(chartDir); err != nil {
		t.Fatal(err)
	}

	runs := env.helmfileRuns()

	err := Sync(env.cfg, env.u, "dv-pod/hoodi")
	if err == nil || !strings.Contains(err.Error(), chartDir) || !strings.Contains(err.Error(), "editing chart: in") {
		t.Fatalf("missing chart path: %v", err)
	}

	if env.helmfileRuns() != runs {
		t.Error("synced with a missing chart path")
	}
}

func TestUpgrade_LocalChart(t *testing.T) {
	env := newTestEnv(t, true)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.1", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	dir := writeLocalManaged(t, env, chartDir, 3)
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3, chart: "dv-pod-0.24.0"}).handle)

	before, _ := os.ReadFile(filepath.Join(dir, "helmfile.yaml"))

	err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{Version: "0.25.0"})
	if err == nil || err.Error() != "the chart at "+chartDir+" is 0.24.1, not 0.25.0" {
		t.Fatalf("--version mismatch: %v", err)
	}

	if env.helmfileRuns() != 0 {
		t.Fatal("synced despite a --version mismatch")
	}

	if err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{}); err != nil {
		t.Fatalf("Upgrade: %v\n%s", err, env.stdout)
	}

	if want := "Upgrading dv-pod/hoodi: chart dv-pod 0.24.0 → 0.24.1 (local: " + chartDir + ")"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}

	if err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{Version: "0.24.1"}); err != nil {
		t.Fatalf("Upgrade --version <Chart.yaml version>: %v", err)
	}

	if env.helmfileRuns() != 2 {
		t.Errorf("helmfile runs = %d, want 2", env.helmfileRuns())
	}

	after, _ := os.ReadFile(filepath.Join(dir, "helmfile.yaml"))
	if !bytes.Equal(before, after) {
		t.Errorf("helmfile.yaml edited for a local chart:\n%s", after)
	}

	if err := os.RemoveAll(chartDir); err != nil {
		t.Fatal(err)
	}

	if err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{}); err == nil || !strings.Contains(err.Error(), chartDir) {
		t.Errorf("missing chart path: %v", err)
	}
}

func TestUpgrade_RepoChartStillNeedsVersion(t *testing.T) {
	env := newTestEnv(t, true)
	writeManaged(t, env, 3, "mode: enr\n")
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3}).handle)

	err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{})
	if err == nil || !strings.Contains(err.Error(), "--version is required") {
		t.Fatalf("repo chart without --version: %v", err)
	}

	if env.helmfileRuns() != 0 {
		t.Error("synced without a version")
	}
}

func TestResumeAll_SkipsLocalAppWithMissingChart(t *testing.T) {
	env := newTestEnv(t, true)
	gone := filepath.Join(t.TempDir(), "dv-pod")
	writeLocalManaged(t, env, gone, 3)
	useFakeTools(t, (&releaseFake{env: env, exists: false}).handle)

	ResumeAll(env.cfg, env.u)

	if env.helmfileRuns() != 0 {
		t.Error("re-synced an app whose local chart is gone")
	}

	if out := env.stdout.String(); !strings.Contains(out, "Skipping app dv-pod/hoodi") || !strings.Contains(out, gone) {
		t.Errorf("no skip warning naming the path:\n%s", out)
	}
}

func TestPrintSellHint_LocalChartJudgedByChartYamlName(t *testing.T) {
	env := newTestEnv(t, true)
	// A dv-pod copy in a directory with an innocent name, installed as "web".
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "web-frontend"), "dv-pod", "0.24.0", "")
	dir := env.writeDeployment(t, "web", "a", map[string]string{
		"helmfile.yaml": "releases:\n  - name: web-a\n    namespace: web-a\n    chart: " + chartDir + "\n",
		"values.yaml":   "a: 1\n",
	})

	// The recorded name is stale/innocent too: only Chart.yaml tells.
	if err := saveAppMeta(dir, &AppMeta{
		Release: "web-a", Namespace: "web-a", ChartName: "web-frontend",
		ChartSource: ChartSourceLocal, ChartPath: chartDir, ValuesMode: ValuesModeOverrides,
	}); err != nil {
		t.Fatal(err)
	}

	calls := useFakeTools(t, func(string, string, []string, []byte) (string, error) {
		return "web-a 8080,\n", nil
	})

	PrintSellHint(env.cfg, env.u, "web/a")

	if len(*calls) != 0 || strings.Contains(env.stdout.String(), "obol sell") {
		t.Errorf("sell hint for a local dv-pod chart: calls %+v\n%s", *calls, env.stdout)
	}

	// A hand-edited helmfile pointing at a local path (no chartSource in
	// obol-app.yaml) is local too.
	if err := saveAppMeta(dir, &AppMeta{Release: "web-a", Namespace: "web-a", ValuesMode: ValuesModeOverrides}); err != nil {
		t.Fatal(err)
	}

	PrintSellHint(env.cfg, env.u, "web/a")

	if len(*calls) != 0 {
		t.Errorf("hand-edited local helmfile bypassed the deny list: %+v", *calls)
	}
}

func TestListEntry_LocalChart(t *testing.T) {
	env := newTestEnv(t, false)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.2", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	dir := writeLocalManaged(t, env, chartDir, 3)

	e := listEntry(dir, "dv-pod", "hoodi")
	if e.Source != ChartSourceLocal || e.Path != chartDir || e.Version != "0.24.2" || e.Chart != "dv-pod" || e.Error != "" {
		t.Errorf("listEntry = %+v", e)
	}

	if err := List(env.cfg, env.u, ListOptions{}); err != nil {
		t.Fatal(err)
	}

	if want := "dv-pod/hoodi (chart: dv-pod 0.24.2 (local: " + chartDir + "))"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}

	_ = os.RemoveAll(chartDir)

	if e := listEntry(dir, "dv-pod", "hoodi"); e.Source != ChartSourceLocal || e.Error == "" {
		t.Errorf("missing local chart not reported: %+v", e)
	}

	writeManaged(t, env, 3, "a: 1\n") // overwrites dv-pod/hoodi with a repo chart

	if e := listEntry(dir, "dv-pod", "hoodi"); e.Source != "repo" || e.Version != "0.23.0" || e.Path != "" {
		t.Errorf("repo listEntry = %+v", e)
	}
}

func TestGenerateHelmfile_LocalPathQuoted(t *testing.T) {
	dir := t.TempDir()
	chart := &ChartReference{Original: "/x/my charts/a: b #c", Format: FormatLocal, ChartName: "a", ChartURL: "/x/my charts/a: b #c", Version: "1.0.0"}

	if err := generateRemoteHelmfile(dir, chart, "a-b", "a-b"); err != nil {
		t.Fatal(err)
	}

	info, err := ParseHelmfile(dir)
	if err != nil || info.Chart != "/x/my charts/a: b #c" || info.Version != "" {
		t.Errorf("ParseHelmfile = %+v, %v", info, err)
	}
}

func TestInstall_LocalAdoptWithReleaseAndNamespace(t *testing.T) {
	env := newTestEnv(t, true)
	noArtifactHub(t)

	calls := useFakeTools(t, func(tool, args string, argv []string, stdin []byte) (string, error) {
		switch {
		case tool == "helm" && args == "history my-dv-pod -n dv-pod --max 1 -o json":
			return `[{"revision":4,"status":"deployed","chart":"dv-pod-0.23.0"}]`, nil
		case tool == "helm" && strings.HasPrefix(args, "get values my-dv-pod -n dv-pod"):
			return "charon:\n  nickname: mine\n", nil
		}

		return localInstallFake(t)(tool, args, argv, stdin)
	})

	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", dvPodExample)

	err := Install(env.cfg, env.u, chartDir, InstallOptions{
		ID: "hoodi", Namespace: "dv-pod", Release: "my-dv-pod", Adopt: true,
	})
	if err != nil {
		t.Fatalf("Install --adopt: %v\n%s", err, env.stdout)
	}

	dir := deploymentDirFor(env.cfg, "dv-pod", "hoodi")

	meta, err := loadAppMeta(dir, "dv-pod", "hoodi")
	if err != nil {
		t.Fatal(err)
	}

	if !meta.Local() || meta.Release != "my-dv-pod" || meta.Namespace != "dv-pod" || meta.SyncedRevision != 4 {
		t.Errorf("meta = %+v", meta)
	}

	values, _ := os.ReadFile(filepath.Join(dir, "values.yaml"))
	if !strings.Contains(string(values), "nickname: mine") || strings.Contains(string(values), "statusReaders") {
		t.Errorf("values.yaml not seeded from the adopted release:\n%s", values)
	}

	if !hasCall(*calls, "helm", "get values my-dv-pod -n dv-pod") {
		t.Errorf("adopted values not read: %+v", *calls)
	}
}

// Delete must never need the chart: an app whose local chart path is gone
// can still be removed, in both modes.
func TestDelete_LocalAppWithMissingChart(t *testing.T) {
	for _, deleteData := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleteData=%v", deleteData), func(t *testing.T) {
			env := newTestEnv(t, true)
			chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", "")
			writeLocalManaged(t, env, chartDir, 3)

			if err := os.RemoveAll(chartDir); err != nil {
				t.Fatal(err)
			}

			calls := useFakeTools(t, nsFake{
				nsExists: true, pvcs: "charon-data-dv-pod-hoodi-0\n",
				secrets: "dv-pod-hoodi-dv-pod-enr-key\tOpaque\tcharon-enr-private-key,\n", release: true,
			}.handle)

			if err := Delete(env.cfg, env.u, "dv-pod/hoodi", DeleteOptions{Yes: true, DeleteData: deleteData}); err != nil {
				t.Fatalf("Delete with a missing chart path: %v\n%s", err, env.stdout)
			}

			want := "helm"
			if deleteData {
				want = "kubectl"
			}

			if len(*calls) == 0 || !hasCall(*calls, want, map[bool]string{false: "uninstall dv-pod-hoodi -n dv-pod-hoodi", true: "delete namespace dv-pod-hoodi"}[deleteData]) {
				t.Errorf("expected the release/namespace removal: %+v", *calls)
			}
		})
	}
}

// app list shows what helm reports as deployed for a local chart, with the
// source's newer Chart.yaml version beside it; JSON has both.
func TestList_LocalChartDeployedVersion(t *testing.T) {
	env := newTestEnv(t, true)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	writeLocalManaged(t, env, chartDir, 6)
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 6, chart: "dv-pod-0.23.9-test"}).handle)

	if err := List(env.cfg, env.u, ListOptions{}); err != nil {
		t.Fatal(err)
	}

	if want := "dv-pod/hoodi (chart: dv-pod 0.23.9-test (local: " + chartDir + ", source now 0.24.0))"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}

	entries := []AppListEntry{listEntry(deploymentDirFor(env.cfg, "dv-pod", "hoodi"), "dv-pod", "hoodi")}
	fillDeployedVersions(env.cfg, entries)

	raw, _ := json.Marshal(entries[0])
	if got := string(raw); !strings.Contains(got, `"version":"0.24.0"`) || !strings.Contains(got, `"deployed_version":"0.23.9-test"`) {
		t.Errorf("JSON entry = %s", got)
	}
}

// helm unreachable or slow: list doesn't wait past listHelmTimeout and
// falls back to the version obol app last synced.
func TestList_LocalChartHelmSlowFallsBack(t *testing.T) {
	env := newTestEnv(t, true)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	dir := writeLocalManaged(t, env, chartDir, 6)

	meta, err := loadAppMeta(dir, "dv-pod", "hoodi")
	if err != nil {
		t.Fatal(err)
	}

	meta.SyncedChartVersion = "0.23.9-test"
	if err := saveAppMeta(dir, meta); err != nil {
		t.Fatal(err)
	}

	useFakeTools(t, func(string, string, []string, []byte) (string, error) { return "", errors.New("unexpected") })

	orig, origTimeout := runToolContext, listHelmTimeout
	t.Cleanup(func() { runToolContext, listHelmTimeout = orig, origTimeout })

	listHelmTimeout = 20 * time.Millisecond
	runToolContext = func(ctx context.Context, _ string, _, _ []string, _ []byte) ([]byte, error) {
		<-ctx.Done() // a cluster that never answers

		return nil, ctx.Err()
	}

	start := time.Now()

	if err := List(env.cfg, env.u, ListOptions{}); err != nil {
		t.Fatal(err)
	}

	if time.Since(start) > 2*time.Second {
		t.Errorf("list waited %v", time.Since(start))
	}

	if want := "dv-pod 0.23.9-test (local: " + chartDir + ", source now 0.24.0))"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}
}
