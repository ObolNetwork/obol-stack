package app

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// ChartSourceLocal is AppMeta.ChartSource for a chart installed from a
// directory or .tgz on this machine.
const ChartSourceLocal = "local"

// Limits for reading a local chart archive in-process.
const (
	maxChartFileBytes    = 1 << 20   // Chart.yaml, the example values
	maxChartArchiveBytes = 256 << 20 // uncompressed bytes scanned
	maxChartArchiveFiles = 20000     // entries scanned
)

// Chart.yaml name and version shapes accepted for local charts: no path
// separators, no "." / "..", one line.
var (
	localChartNameRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,252}$`)
	localChartVersionRE = regexp.MustCompile(`^v?[0-9]+(\.[0-9]+){0,2}([-+][0-9A-Za-z.+-]*)?$`)
)

// localChart is a chart read from a directory or .tgz on disk.
type localChart struct {
	Path    string // absolute; symlinks resolved
	Archive bool   // .tgz rather than a directory
	Name    string // Chart.yaml name
	Version string // Chart.yaml version

	exampleValues []byte // values-examples/obol-stack.yaml, nil when absent
}

// isLocalChartRef reports whether an install reference names a chart on
// disk. The rule, in order:
//   - a reference starting with ".", "/" or "~" is always a local path
//     (./dir, ../dir, /abs/dir, ~/dir, ./chart.tgz), whether or not it
//     exists: a missing path is an error, never a repo lookup;
//   - a reference without "://" that ends in ".tgz" is a local archive when
//     that file exists;
//   - anything else (repo/chart[@version], https://, oci://) is not local,
//     even if a directory of that name exists (use ./charts/x for that).
func isLocalChartRef(ref string) bool {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.Contains(ref, "://") {
		return false
	}

	if strings.HasPrefix(ref, ".") || strings.HasPrefix(ref, "/") || strings.HasPrefix(ref, "~") {
		return true
	}

	if strings.HasSuffix(ref, ".tgz") {
		if st, err := os.Stat(ref); err == nil && st.Mode().IsRegular() {
			return true
		}
	}

	return false
}

// isLocalChartField reports whether a helmfile `chart:` value is a path on
// disk (as written by a local install, or hand-edited to one).
func isLocalChartField(chart string) bool {
	chart = strings.TrimSpace(chart)
	if chart == "" || strings.Contains(chart, "://") {
		return false
	}

	return strings.HasPrefix(chart, "/") || strings.HasPrefix(chart, "./") || strings.HasPrefix(chart, "../") ||
		chart == "." || chart == ".."
}

// expandLocalChartPath turns a local reference into an absolute, cleaned
// path (~ and ~/ expand to the home directory; ~user is not supported).
func expandLocalChartPath(ref string) (string, error) {
	ref = strings.TrimSpace(ref)

	if ref == "~" || strings.HasPrefix(ref, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("expand %s: %w", ref, err)
		}

		ref = filepath.Join(home, strings.TrimPrefix(ref, "~"))
	} else if strings.HasPrefix(ref, "~") {
		return "", fmt.Errorf("chart path %s: only ~ and ~/ are expanded; use an absolute path", ref)
	}

	abs, err := filepath.Abs(ref)
	if err != nil {
		return "", err
	}

	return abs, nil
}

// loadLocalChart validates a chart on disk and reads its Chart.yaml and
// Obol Stack example values. chartPath must be absolute. A directory must
// contain Chart.yaml; a file must be a .tgz chart archive.
func loadLocalChart(chartPath string) (*localChart, error) {
	if strings.ContainsAny(chartPath, "\n\r\x00") {
		return nil, fmt.Errorf("chart path %q contains control characters", chartPath)
	}

	resolved, err := filepath.EvalSymlinks(chartPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("local chart %s does not exist", chartPath)
		}

		return nil, fmt.Errorf("local chart %s: %w", chartPath, err)
	}

	st, err := os.Stat(resolved)
	if err != nil {
		return nil, fmt.Errorf("local chart %s: %w", chartPath, err)
	}

	lc := &localChart{Path: resolved}

	var chartYAML []byte

	switch {
	case st.IsDir():
		chartYAML, err = readFileWithin(resolved, "Chart.yaml")
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("%s is not a chart: no Chart.yaml in it", chartPath)
			}

			return nil, fmt.Errorf("read %s: %w", filepath.Join(chartPath, "Chart.yaml"), err)
		}

		if ex, err := readFileWithin(resolved, stackExampleValuesPath); err == nil {
			lc.exampleValues = ex
		}
	case st.Mode().IsRegular() && strings.HasSuffix(resolved, ".tgz"):
		lc.Archive = true

		chartYAML, lc.exampleValues, err = readChartArchive(resolved)
		if err != nil {
			return nil, fmt.Errorf("chart archive %s: %w", chartPath, err)
		}
	default:
		return nil, fmt.Errorf("%s is not a chart: expected a directory with Chart.yaml or a .tgz archive", chartPath)
	}

	var meta struct {
		Name    string `yaml:"name"`
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(chartYAML, &meta); err != nil {
		return nil, fmt.Errorf("parse Chart.yaml of %s: %w", chartPath, err)
	}

	if meta.Name == "" || meta.Version == "" {
		return nil, fmt.Errorf("the Chart.yaml of %s needs both name and version", chartPath)
	}

	// Helm validates these when it loads the chart; we read Chart.yaml
	// ourselves, and the name becomes a directory (applications/<name>/)
	// and both land in helmfile.yaml, so hold them to helm's shape.
	if !localChartNameRE.MatchString(meta.Name) {
		return nil, fmt.Errorf("the Chart.yaml of %s has an invalid name %q (letters, digits, '.', '_', '-')", chartPath, meta.Name)
	}

	if !localChartVersionRE.MatchString(meta.Version) {
		return nil, fmt.Errorf("the Chart.yaml of %s has an invalid version %q (want SemVer, e.g. 0.24.0)", chartPath, meta.Version)
	}

	lc.Name, lc.Version = meta.Name, meta.Version

	if len(strings.TrimSpace(string(lc.exampleValues))) == 0 {
		lc.exampleValues = nil
	}

	return lc, nil
}

// readFileWithin reads root/rel without following a symlink out of root
// (root must already have its symlinks resolved). Only regular files are
// read, up to maxChartFileBytes.
func readFileWithin(root, rel string) ([]byte, error) {
	target, err := filepath.EvalSymlinks(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		return nil, err
	}

	if r, err := filepath.Rel(root, target); err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) || filepath.IsAbs(r) {
		return nil, fmt.Errorf("%s points outside the chart directory", rel)
	}

	st, err := os.Stat(target)
	if err != nil {
		return nil, err
	}

	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", rel)
	}

	if st.Size() > maxChartFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", rel, maxChartFileBytes)
	}

	return os.ReadFile(target)
}

// readChartArchive reads <top>/Chart.yaml and <top>/values-examples/
// obol-stack.yaml from a chart .tgz in memory, never extracting it. The
// whole archive is scanned and refused when an entry is absolute, has a ".."
// component, or sits outside the single top-level directory (tar slip), so
// helm never gets an archive we would not have extracted ourselves.
func readChartArchive(archivePath string) (chartYAML, example []byte, err error) {
	f, err := os.Open(archivePath)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, nil, fmt.Errorf("not a gzip archive: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(io.LimitReader(gz, maxChartArchiveBytes))
	top := ""

	for n := 0; ; n++ {
		if n >= maxChartArchiveFiles {
			return nil, nil, fmt.Errorf("more than %d entries", maxChartArchiveFiles)
		}

		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}

		if err != nil {
			return nil, nil, fmt.Errorf("read archive: %w", err)
		}

		// pax global headers carry no file.
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}

		name := hdr.Name
		if strings.Contains(name, "\\") || path.IsAbs(name) || filepath.IsAbs(name) || hasDotDot(name) {
			return nil, nil, fmt.Errorf("unsafe entry %q (absolute or escapes the chart directory)", name)
		}

		clean := path.Clean(name)
		first, rest, _ := strings.Cut(clean, "/")

		if top == "" {
			top = first
		} else if first != top {
			return nil, nil, fmt.Errorf("entries in more than one top-level directory (%s, %s)", top, first)
		}

		if hdr.Typeflag == tar.TypeSymlink || hdr.Typeflag == tar.TypeLink {
			// Helm refuses links in chart archives; so do we.
			return nil, nil, fmt.Errorf("link entry %q", name)
		}

		var dst *[]byte

		switch rest {
		case "Chart.yaml":
			dst = &chartYAML
		case stackExampleValuesPath:
			dst = &example
		default:
			continue
		}

		if hdr.Typeflag != tar.TypeReg {
			return nil, nil, fmt.Errorf("%s is not a regular file", name)
		}

		if hdr.Size > maxChartFileBytes {
			return nil, nil, fmt.Errorf("%s is larger than %d bytes", name, maxChartFileBytes)
		}

		data, err := io.ReadAll(io.LimitReader(tr, maxChartFileBytes))
		if err != nil {
			return nil, nil, fmt.Errorf("read %s: %w", name, err)
		}

		*dst = data
	}

	if chartYAML == nil {
		return nil, nil, errors.New("no <chart>/Chart.yaml in it")
	}

	return chartYAML, example, nil
}

// hasDotDot reports whether a slash-separated archive path has a ".."
// element.
func hasDotDot(name string) bool {
	for el := range strings.SplitSeq(name, "/") {
		if el == ".." {
			return true
		}
	}

	return false
}

// localChartLabel is how list/sync/upgrade show a local chart:
// "dv-pod 0.24.0 (local: /path)".
func localChartLabel(lc *localChart) string {
	return fmt.Sprintf("%s %s (local: %s)", lc.Name, lc.Version, lc.Path)
}

// missingLocalChartError explains a local app whose chart path is gone.
func missingLocalChartError(identifier, chartPath string, err error) error {
	appName, id, _ := parseDeploymentIdentifier(identifier)

	// Not "install --force": that rebuilds values.yaml from the chart
	// example and flags, which would drop the operator's overrides (an
	// operator address, a config hash). helmfile.yaml's chart: line is what
	// helmfile and obol read, so repointing it keeps everything else.
	return fmt.Errorf("app %s was installed from the local chart %s, which can't be read: %w\n"+
		"Restore it there, or point the app at another copy by editing chart: in %s (values.yaml is kept), then run: obol app sync %s/%s",
		identifier, chartPath, err, filepath.Join("applications", appName, id, "helmfile.yaml"), appName, id)
}
