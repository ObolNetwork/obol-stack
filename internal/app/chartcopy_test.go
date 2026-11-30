package app

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/ui"
	"gopkg.in/yaml.v3"
)

// writeDepCharts creates <root>/src/parent (chart "deptest", depending on
// file://../child) and <root>/src/child, and returns the parent path with
// symlinks resolved.
func writeDepCharts(t *testing.T) string {
	t.Helper()

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	files := map[string]string{
		"src/child/Chart.yaml":             "apiVersion: v2\nname: child\nversion: 0.1.0\n",
		"src/child/templates/cm.yaml":      "kind: ConfigMap\nmetadata: {name: child-cm}\n",
		"src/parent/Chart.yaml":            "apiVersion: v2\nname: deptest\nversion: 0.1.0\ndependencies:\n  - name: child\n    version: 0.1.0\n    repository: file://../child\n",
		"src/parent/templates/cm.yaml":     "kind: ConfigMap\nmetadata: {name: parent-cm}\n",
		"src/parent/.git/config":           "[core]\n",
		"src/parent/files/inside.txt":      "inside\n",
		"outside/secret.txt":               "not part of the chart\n",
		"src/parent/templates/helpers.tpl": "{{/* helpers */}}\n",
	}

	for name, body := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	parent := filepath.Join(root, "src", "parent")

	// One symlink that stays in the chart, one that leaves it.
	if err := os.Symlink(filepath.Join(parent, "files", "inside.txt"), filepath.Join(parent, "files", "link-in.txt")); err != nil {
		t.Fatal(err)
	}

	if err := os.Symlink(filepath.Join(root, "outside", "secret.txt"), filepath.Join(parent, "files", "link-out.txt")); err != nil {
		t.Fatal(err)
	}

	// A link to a directory in the chart: copied as a directory, without
	// losing the real one.
	if err := os.Symlink(filepath.Join(parent, "templates"), filepath.Join(parent, "aaa")); err != nil {
		t.Fatal(err)
	}

	return parent
}

// snapshotTree lists every path under dir with its content (symlinks as
// their target), to compare a source tree before and after.
func snapshotTree(t *testing.T, dir string) map[string]string {
	t.Helper()

	out := map[string]string{}

	err := filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, _ := filepath.Rel(dir, p)

		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, _ := os.Readlink(p)
			out[rel] = "-> " + target
		case info.Mode().IsRegular():
			data, _ := os.ReadFile(p)
			out[rel] = string(data)
		default:
			out[rel] = "dir"
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	return out
}

// useDepBuildingHelmfile replaces the helmfile stub with one that acts like
// helmfile on a chart with dependencies: it writes Chart.lock and charts/
// into the chart directory its -f file names. It fails when the chart's
// ../child is missing (relative file:// dependency not resolvable) or when
// a Chart.lock from an earlier run is still there (copy not refreshed).
func useDepBuildingHelmfile(t *testing.T, env *testEnv) {
	t.Helper()

	log := env.helmfileLog
	writeExec(t, filepath.Join(env.cfg.BinDir, "helmfile"), `#!/bin/sh
echo "$@" >> '`+log+`'
f=""; prev=""
for a in "$@"; do if [ "$prev" = "-f" ]; then f="$a"; fi; prev="$a"; done
cp "$f" '`+log+`.helmfile'
chart=$(sed -n 's/^ *chart: "\(.*\)"$/\1/p' "$f")
echo "$chart" > '`+log+`.chart'
[ -f "$chart/../child/Chart.yaml" ] || { echo "no ../child next to $chart" >&2; exit 1; }
[ ! -e "$chart/Chart.lock" ] || { echo "stale Chart.lock in $chart" >&2; exit 1; }
touch "$chart/Chart.lock" && mkdir -p "$chart/charts" && : > "$chart/charts/child-0.1.0.tgz"
`)
}

func TestSync_LocalChartWithDependenciesNeverWritesSource(t *testing.T) {
	env := newTestEnv(t, true)
	useDepBuildingHelmfile(t, env)

	parent := writeDepCharts(t)
	before := snapshotTree(t, filepath.Dir(parent))

	dir := writeLocalManaged(t, env, parent, 3)
	helmfileBefore, _ := os.ReadFile(filepath.Join(dir, "helmfile.yaml"))

	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3, chart: "deptest-0.1.0"}).handle)

	if err := Sync(env.cfg, env.u, "dv-pod/hoodi"); err != nil {
		t.Fatalf("Sync: %v\n%s", err, env.stdout)
	}

	// The link out of the chart is named in a notice that points at plain helm.
	if out := env.stdout.String(); !strings.Contains(out, "link-out.txt") || !strings.Contains(out, "obol helm upgrade --install") {
		t.Errorf("no notice about the skipped symlink:\n%s", out)
	}

	copyDir := filepath.Join(dir, ".chart", "deptest", "parent") // ../child sits next to it

	chartUsed, _ := os.ReadFile(env.helmfileLog + ".chart")
	if got := strings.TrimSpace(string(chartUsed)); got != copyDir {
		t.Fatalf("helmfile deployed chart %q, want the copy %q", got, copyDir)
	}

	if after := snapshotTree(t, filepath.Dir(parent)); !equalMaps(before, after) {
		t.Errorf("sync changed the source tree:\nbefore %v\nafter  %v", before, after)
	}

	if after, _ := os.ReadFile(filepath.Join(dir, "helmfile.yaml")); !bytes.Equal(helmfileBefore, after) {
		t.Errorf("helmfile.yaml changed:\n%s", after)
	}

	if _, err := os.Stat(filepath.Join(dir, syncHelmfileName)); !os.IsNotExist(err) {
		t.Errorf("%s left behind: %v", syncHelmfileName, err)
	}

	// The generated helmfile kept everything but chart:.
	var rendered struct {
		Releases []struct {
			Name   string   `yaml:"name"`
			Chart  string   `yaml:"chart"`
			Values []string `yaml:"values"`
		} `yaml:"releases"`
	}

	data, _ := os.ReadFile(env.helmfileLog + ".helmfile")
	if err := yaml.Unmarshal(data, &rendered); err != nil || len(rendered.Releases) != 1 {
		t.Fatalf("generated helmfile: %v\n%s", err, data)
	}

	if r := rendered.Releases[0]; r.Name != "dv-pod-hoodi" || r.Chart != copyDir || len(r.Values) != 1 || r.Values[0] != "values.yaml" {
		t.Errorf("generated helmfile release = %+v", r)
	}

	// Copy rules: no .git, no symlink out of the chart; the in-chart
	// symlink became a regular file; the dependency came along.
	for rel, want := range map[string]bool{
		".git":                   false,
		"files/link-out.txt":     false,
		"files/link-in.txt":      true,
		"templates/cm.yaml":      true,
		"aaa/cm.yaml":            true,
		"../child/Chart.yaml":    true,
		"charts/child-0.1.0.tgz": true,
	} {
		info, err := os.Lstat(filepath.Join(copyDir, filepath.FromSlash(rel)))
		if got := err == nil; got != want {
			t.Errorf("%s in copy: exists=%v, want %v", rel, got, want)
		}

		if err == nil && info.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s is a symlink in the copy", rel)
		}
	}

	// The next sync starts from a fresh copy (the stub refuses a stale
	// Chart.lock) and picks up source changes.
	if err := os.WriteFile(filepath.Join(parent, "templates", "cm.yaml"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := os.Remove(filepath.Join(parent, "templates", "helpers.tpl")); err != nil {
		t.Fatal(err)
	}

	if err := Sync(env.cfg, env.u, "dv-pod/hoodi"); err != nil {
		t.Fatalf("second Sync: %v\n%s", err, env.stdout)
	}

	if got, _ := os.ReadFile(filepath.Join(copyDir, "templates", "cm.yaml")); string(got) != "changed\n" {
		t.Errorf("copy not refreshed: cm.yaml = %q", got)
	}

	if _, err := os.Stat(filepath.Join(copyDir, "templates", "helpers.tpl")); !os.IsNotExist(err) {
		t.Errorf("file removed from the source is still in the copy: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(dir, ".chart"))
	if len(entries) != 1 || entries[0].Name() != "deptest" {
		t.Errorf(".chart holds %v, want only deptest", entries)
	}
}

func equalMaps(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}

	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}

	return true
}

func TestSync_LocalChartArchiveNotCopied(t *testing.T) {
	env := newTestEnv(t, true)
	tgz := writeTgz(t, filepath.Join(t.TempDir(), "dv-pod-0.24.0.tgz"), []tarEntry{
		{name: "dv-pod/Chart.yaml", body: "apiVersion: v2\nname: dv-pod\nversion: 0.24.0\n"},
	})
	tgz, _ = filepath.EvalSymlinks(tgz)
	dir := writeLocalManaged(t, env, tgz, 3)
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3, chart: "dv-pod-0.24.0"}).handle)

	if err := Sync(env.cfg, env.u, "dv-pod/hoodi"); err != nil {
		t.Fatalf("Sync: %v\n%s", err, env.stdout)
	}

	if _, err := os.Stat(filepath.Join(dir, ".chart")); !os.IsNotExist(err) {
		t.Errorf("a .tgz chart was copied: %v", err)
	}

	log, _ := os.ReadFile(env.helmfileLog)
	if !strings.Contains(string(log), "-f "+filepath.Join(dir, "helmfile.yaml")+" sync") {
		t.Errorf("a .tgz chart should sync helmfile.yaml itself: %s", log)
	}
}

func TestStageLocalChart_SizeCap(t *testing.T) {
	parent := writeDepCharts(t)

	orig := maxChartCopyBytes
	maxChartCopyBytes = 64

	t.Cleanup(func() { maxChartCopyBytes = orig })

	if err := os.WriteFile(filepath.Join(parent, "big.bin"), bytes.Repeat([]byte("x"), 100), 0o644); err != nil {
		t.Fatal(err)
	}

	lc, err := loadLocalChart(parent)
	if err != nil {
		t.Fatal(err)
	}

	deployment := t.TempDir()

	_, _, err = stageLocalChart(deployment, parent, lc)
	if err == nil || !strings.Contains(err.Error(), "is larger than") || !strings.Contains(err.Error(), parent) {
		t.Fatalf("size cap: %v", err)
	}

	entries, _ := os.ReadDir(filepath.Join(deployment, ".chart"))
	if len(entries) != 0 {
		t.Errorf("a failed copy left %v behind", entries)
	}
}

func TestStageLocalChart_SymlinkLoopSkipped(t *testing.T) {
	parent := writeDepCharts(t)

	if err := os.Symlink(parent, filepath.Join(parent, "files", "loop")); err != nil {
		t.Fatal(err)
	}

	lc, err := loadLocalChart(parent)
	if err != nil {
		t.Fatal(err)
	}

	copyDir, _, err := stageLocalChart(t.TempDir(), parent, lc)
	if err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(filepath.Join(copyDir, "templates", "cm.yaml")); err != nil {
		t.Errorf("templates missing from the copy: %v", err)
	}

	if _, err := os.Stat(filepath.Join(copyDir, "files", "loop", "Chart.yaml")); err == nil {
		t.Error("followed a link to the chart root")
	}
}

// TestStageLocalChart_RealHelmDependencyBuild runs the real helm on a copy
// of a chart with a committed Chart.lock and a relative file://
// dependency: the copy's lock must still match (helm refuses an
// out-of-sync lock), and the source must stay untouched.
func TestStageLocalChart_RealHelmDependencyBuild(t *testing.T) {
	helm, err := exec.LookPath("helm")
	if err != nil || testing.Short() {
		t.Skip("helm not on PATH")
	}

	parent := writeDepCharts(t)

	home := t.TempDir()
	helmEnv := append(os.Environ(),
		"HELM_CONFIG_HOME="+filepath.Join(home, "config"),
		"HELM_CACHE_HOME="+filepath.Join(home, "cache"),
		"HELM_DATA_HOME="+filepath.Join(home, "data"),
	)

	run := func(dir string) {
		t.Helper()

		cmd := exec.Command(helm, "dependency", "build", "--skip-refresh", dir)
		cmd.Env = helmEnv

		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("helm dependency build %s: %v\n%s", dir, err, out)
		}
	}

	// The operator's committed lock (built once in the source, charts/
	// removed again as if it were gitignored).
	run(parent)

	if err := os.RemoveAll(filepath.Join(parent, "charts")); err != nil {
		t.Fatal(err)
	}

	before := snapshotTree(t, filepath.Dir(parent))

	lc, err := loadLocalChart(parent)
	if err != nil {
		t.Fatal(err)
	}

	copyDir, _, err := stageLocalChart(t.TempDir(), parent, lc)
	if err != nil {
		t.Fatal(err)
	}

	run(copyDir)

	if _, err := os.Stat(filepath.Join(copyDir, "charts", "child-0.1.0.tgz")); err != nil {
		t.Errorf("dependency not built in the copy: %v", err)
	}

	if after := snapshotTree(t, filepath.Dir(parent)); !equalMaps(before, after) {
		t.Errorf("helm wrote into the source tree:\nbefore %v\nafter  %v", before, after)
	}
}

// syncRecordProbe is a stdout that, when the helmfile result line is
// written, notes which revision obol-app.yaml records at that moment.
type syncRecordProbe struct {
	bytes.Buffer

	dir      string
	recorded int
	seen     bool
}

func (p *syncRecordProbe) Write(b []byte) (int, error) {
	if !p.seen && strings.Contains(string(b), "Running helmfile sync (") {
		p.seen = true

		if meta, err := loadAppMeta(p.dir, "dv-pod", "hoodi"); err == nil {
			p.recorded = meta.SyncedRevision
		}
	}

	return p.Buffer.Write(b)
}

func TestSync_RecordWrittenBeforeAnyOutputAfterHelmfile(t *testing.T) {
	env := newTestEnv(t, true)
	dir := writeManaged(t, env, 3, "mode: enr\n")
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3}).handle)

	probe := &syncRecordProbe{dir: dir}
	u := ui.NewForTest(probe, probe)

	if err := Sync(env.cfg, u, "dv-pod/hoodi"); err != nil {
		t.Fatalf("Sync: %v\n%s", err, probe.String())
	}

	if !probe.seen {
		t.Fatalf("no helmfile result line in:\n%s", probe.String())
	}

	if probe.recorded != 4 {
		t.Errorf("obol-app.yaml recorded revision %d when the first line after helmfile was printed, want 4", probe.recorded)
	}
}

func TestIsDowngrade(t *testing.T) {
	for _, tc := range []struct {
		deployed, target string
		want             bool
	}{
		{"0.24.1-test", "0.24.0", true},
		{"0.24.0", "0.23.9", true},
		{"1.0.0", "0.99.0", true},
		{"0.24.0", "0.24.0", false},
		{"0.24.0", "0.24.1", false},
		{"0.24.0-rc1", "0.24.0", false},
		{"", "0.24.0", false},
		{"0.24.0", "", false},
		{"garbage", "0.1.0", false},
		{"0.24.0", "garbage", false},
	} {
		if got := isDowngrade(tc.deployed, tc.target); got != tc.want {
			t.Errorf("isDowngrade(%q, %q) = %v, want %v", tc.deployed, tc.target, got, tc.want)
		}
	}
}

func TestUpgrade_LocalChartDowngradeNote(t *testing.T) {
	env := newTestEnv(t, true)
	chartDir := writeChartDir(t, filepath.Join(t.TempDir(), "dv-pod"), "dv-pod", "0.24.0", "")
	chartDir, _ = filepath.EvalSymlinks(chartDir)
	writeLocalManaged(t, env, chartDir, 3)
	useFakeTools(t, (&releaseFake{env: env, exists: true, baseRev: 3, chart: "dv-pod-0.24.1-test"}).handle)

	if err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{}); err != nil {
		t.Fatalf("Upgrade: %v\n%s", err, env.stdout)
	}

	if want := "Note: chart 0.24.0 is older than the deployed 0.24.1-test, so this is a downgrade"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}

	// No "new chart settings" to point at after a downgrade.
	if out := env.stdout.String(); strings.Contains(out, "New chart settings") || !strings.Contains(out, "values.yaml was not changed.") {
		t.Errorf("closing line after a downgrade:\n%s", out)
	}
}

func TestUpgrade_RepoChartDowngradeNote(t *testing.T) {
	env := newTestEnv(t, true)
	writeManaged(t, env, 3, "mode: enr\n")
	useFakeTools(t, func(tool, args string, argv []string, stdin []byte) (string, error) {
		if tool == "helm" && strings.HasPrefix(args, "show chart") {
			return "name: dv-pod\nversion: 0.22.0\n", nil
		}

		return (&releaseFake{env: env, exists: true, baseRev: 3}).handle(tool, args, argv, stdin)
	})

	err := Upgrade(env.cfg, env.u, "dv-pod/hoodi", UpgradeOptions{Version: "0.22.0"})
	if err != nil {
		t.Fatalf("Upgrade: %v\n%s", err, env.stdout)
	}

	if want := "Note: chart 0.22.0 is older than the deployed 0.23.0, so this is a downgrade"; !strings.Contains(env.stdout.String(), want) {
		t.Errorf("missing %q in:\n%s", want, env.stdout)
	}

	// No "new chart settings" to point at after a downgrade.
	if out := env.stdout.String(); strings.Contains(out, "New chart settings") || !strings.Contains(out, "values.yaml was not changed.") {
		t.Errorf("closing line after a downgrade:\n%s", out)
	}
}

func TestList_SkipsNonAppStateDirs(t *testing.T) {
	env := newTestEnv(t, false)
	writeManaged(t, env, 3, "mode: enr\n")
	env.writeDeployment(t, "hermes", "obol-agent", map[string]string{
		"helmfile.yaml": "releases:\n  - name: hermes\n    namespace: hermes-obol-agent\n    chart: obol/hermes\n    version: \"2.0.2\"\n",
	})

	if err := List(env.cfg, env.u, ListOptions{}); err != nil {
		t.Fatal(err)
	}

	out := env.stdout.String()
	if strings.Contains(out, "hermes") || !strings.Contains(out, "dv-pod/hoodi") || !strings.Contains(out, "Total: 1 ") {
		t.Errorf("list output:\n%s", out)
	}
}

// The plain-helm hint carries the app's values (run without them it
// deploys the chart defaults) and says obol app then sees drift.
func TestWarnSkippedChartLinks_HintKeepsValues(t *testing.T) {
	var out bytes.Buffer

	u := ui.NewForTest(&out, &out)
	meta := &AppMeta{Release: "scratch-d", Namespace: "scratch-d", ChartPath: "/src/dv-pod"}

	warnSkippedChartLinks(u, []string{"files/out"}, meta, "/cfg/applications/scratch/d/values.yaml")

	got := out.String()
	for _, want := range []string{
		"obol helm upgrade --install scratch-d /src/dv-pod -n scratch-d --create-namespace -f /cfg/applications/scratch/d/values.yaml",
		"changed outside it",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
}
