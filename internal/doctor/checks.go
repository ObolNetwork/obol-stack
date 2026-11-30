package doctor

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/agentruntime"
	"github.com/ObolNetwork/obol-stack/internal/defaults"
	"github.com/ObolNetwork/obol-stack/internal/model"
	"github.com/ObolNetwork/obol-stack/internal/stackversion"
	"github.com/ObolNetwork/obol-stack/internal/tools"
	"github.com/ObolNetwork/obol-stack/internal/tunnel"
	"github.com/ObolNetwork/obol-stack/internal/update"
	"github.com/ObolNetwork/obol-stack/internal/version"
)

// ClusterCheckID runs first; checks with NeedsCluster wait on its result.
const ClusterCheckID = "cluster"

const gib = 1 << 30

// Checks returns every check in display order. repairs supplies the fixes
// that need UI or side-effecting packages the doctor package doesn't import.
func Checks(r Repairs) []Check {
	return []Check{
		{ID: "docker", Group: GroupHost, Title: "Docker", Run: checkDocker},
		{ID: "disk", Group: GroupHost, Title: "Disk space", Run: checkDisk},
		{ID: "hosts", Group: GroupHost, Title: "obol.stack name", Run: checkHostsEntry},
		{ID: "ports", Group: GroupHost, Title: "Ingress ports", Run: checkPorts},
		{ID: "bind-exposure", Group: GroupHost, Title: "Port exposure", Run: checkBindExposure},
		{ID: "obol", Group: GroupTools, Title: "obol version", Online: true, Run: checkObolVersion},
		{ID: "tools", Group: GroupTools, Title: "Pinned tools", Run: checkTools, Repair: r.InstallTools},
		{ID: ClusterCheckID, Group: GroupStack, Title: "Cluster", Run: checkCluster, Repair: r.RefreshKubeconfig},
		{ID: "stack-version", Group: GroupStack, Title: "Stack version", Run: checkStackVersion},
		{ID: "nodes", Group: GroupStack, Title: "Node", NeedsCluster: true, Run: checkNodes},
		{ID: "pods", Group: GroupStack, Title: "Pods", NeedsCluster: true, Run: checkPods},
		{ID: "releases", Group: GroupStack, Title: "Helm releases", NeedsCluster: true, Run: checkReleases},
		{ID: "models", Group: GroupServices, Title: "Models", NeedsCluster: true, Run: checkModels},
		{ID: "litellm-drift", Group: GroupServices, Title: "LiteLLM router", NeedsCluster: true, Run: checkRouterDrift},
		{ID: "ollama", Group: GroupServices, Title: "Ollama", Run: checkOllama},
		{ID: "eth-restarts", Group: GroupServices, Title: "Ethereum nodes", NeedsCluster: true, Run: checkEthereumRestarts},
		{ID: "ca-bundle", Group: GroupServices, Title: "x402 CA bundle", NeedsCluster: true, Run: checkCABundle, Repair: r.PopulateCABundle},
		{ID: "tunnel", Group: GroupTunnel, Title: "Cloudflare tunnel", NeedsCluster: true, Run: checkTunnel},
		{ID: "wallets", Group: GroupWallets, Title: "Agent wallets", Run: checkWallets},
	}
}

// Repairs are the safe, idempotent fixes --fix may run. Nil entries mean
// the check reports a command instead.
type Repairs struct {
	InstallTools      func(ctx context.Context, e *Env) error
	RefreshKubeconfig func(ctx context.Context, e *Env) error
	PopulateCABundle  func(ctx context.Context, e *Env) error
}

// --- Host ---------------------------------------------------------------

type dockerInfo struct {
	ServerVersion   string `json:"ServerVersion"`
	OperatingSystem string `json:"OperatingSystem"`
	MemTotal        int64  `json:"MemTotal"`
	NCPU            int    `json:"NCPU"`
}

func checkDocker(ctx context.Context, e *Env) Result {
	out, err := e.Run(ctx, "docker", "info", "--format", "{{json .}}")
	if err != nil {
		return fail("Docker isn't reachable", dockerStartHint())
	}

	var d dockerInfo
	if err := json.Unmarshal(out, &d); err != nil || d.ServerVersion == "" {
		return fail("Docker answered but its info is unreadable", dockerStartHint())
	}

	mem := float64(d.MemTotal) / gib
	msg := fmt.Sprintf("%s %s, %.1f GiB memory, %d CPUs", engineName(d.OperatingSystem), d.ServerVersion, mem, d.NCPU)

	// The stack itself needs ~3–4 GiB before local models or chain nodes.
	switch {
	case mem < 3:
		return fail(msg+": too little memory for the stack", "give Docker at least 6 GiB ("+memorySetting(d.OperatingSystem)+")")
	case mem < 6:
		return warn(msg+": tight once agents are busy", "give Docker 6 GiB or more ("+memorySetting(d.OperatingSystem)+")")
	default:
		return ok(msg)
	}
}

func engineName(os string) string {
	switch {
	case strings.Contains(os, "Docker Desktop"):
		return "Docker Desktop"
	case strings.Contains(strings.ToLower(os), "orbstack"):
		return "OrbStack"
	default:
		return "Docker"
	}
}

func memorySetting(os string) string {
	if strings.Contains(os, "Docker Desktop") {
		return "Docker Desktop → Settings → Resources → Memory"
	}

	if strings.Contains(strings.ToLower(os), "orbstack") {
		return "OrbStack → Settings → System → Memory limit"
	}

	return "your Docker VM's memory setting"
}

func dockerStartHint() string {
	if runtime.GOOS == "darwin" {
		return "start Docker Desktop (or OrbStack), then re-run obol doctor"
	}

	return "sudo systemctl start docker (and add yourself to the docker group)"
}

func checkDisk(ctx context.Context, e *Env) Result {
	dir := existingParent(e.Cfg.DataDir)

	free, err := e.FreeBytes(dir)
	if err != nil {
		return skip("can't read free space: " + err.Error())
	}

	msg := fmt.Sprintf("%.0f GiB free for %s", float64(free)/gib, dir)

	switch {
	case free < 2*gib:
		return fail(msg, "free up disk space; agents and the cluster stop writing when it's full")
	case free < 15*gib:
		return warn(msg, "free up disk space before installing chain nodes or pulling models")
	default:
		return ok(msg)
	}
}

func existingParent(path string) string {
	for p := path; p != "" && p != string(filepath.Separator); p = filepath.Dir(p) {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}

	return string(filepath.Separator)
}

func checkHostsEntry(ctx context.Context, e *Env) Result {
	addrs, err := e.LookupHost(ctx, "obol.stack")
	if err == nil && (slices.Contains(addrs, "127.0.0.1") || slices.Contains(addrs, "::1")) {
		return ok("obol.stack → 127.0.0.1")
	}

	got := "doesn't resolve"
	if err == nil {
		got = "resolves to " + strings.Join(addrs, ", ")
	}

	return fail("obol.stack "+got+"; the dashboard and local routes need it on this machine",
		`sudo sh -c 'echo "127.0.0.1 obol.stack" >> /etc/hosts'  (obol stack up also offers to add it)`)
}

// checkPorts: with the stack up, the ingress must answer on :8080; with it
// down, the ports it binds must be free so `obol stack up` can start.
func checkPorts(ctx context.Context, e *Env) Result {
	if e.ClusterUp() {
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1:8080/", nil)
		req.Host = "obol.stack"

		resp, err := e.HTTP.Do(req)
		if err != nil {
			return fail("ingress isn't answering on :8080", "obol stack up  (re-creates the k3d load balancer if it's gone)")
		}

		_ = resp.Body.Close()

		return ok(fmt.Sprintf("ingress answering on :8080 (HTTP %d)", resp.StatusCode))
	}

	ports := []string{"8080", "8443"}
	if runtime.GOOS == "darwin" || os.Geteuid() == 0 {
		ports = append([]string{"80", "443"}, ports...) // binding <1024 needs root elsewhere
	}

	var busy []string

	for _, p := range ports {
		if err := e.Listen(net.JoinHostPort("127.0.0.1", p)); err != nil {
			busy = append(busy, ":"+p)
		}
	}

	if len(busy) > 0 {
		return fail(strings.Join(busy, ", ")+" already in use; obol stack up needs them",
			"find the owner with: lsof -nP -iTCP"+busy[0]+" -sTCP:LISTEN")
	}

	return ok(strings.Join(ports, ", ") + " free")
}

func checkBindExposure(ctx context.Context, e *Env) Result {
	if e.Cfg == nil || defaults.DetectedBackendName(e.Cfg) != "k3d" {
		return skip("applies to k3d clusters")
	}
	stackID := defaults.StackID(e.Cfg)
	if stackID == "" {
		return skip("stack not initialized")
	}
	out, err := e.Run(ctx, "docker", "ps",
		"--filter", "label=k3d.cluster=obol-stack-"+stackID,
		"--format", "{{.Names}}\t{{.Ports}}")
	if err != nil || strings.TrimSpace(string(out)) == "" {
		return skip("cluster containers not running")
	}
	for line := range strings.SplitSeq(strings.TrimSpace(string(out)), "\n") {
		if strings.Contains(line, "0.0.0.0:") || strings.Contains(line, ":::") || strings.Contains(line, "[::]:") {
			// Info, not warn: every cluster created before v0.19 binds
			// 0.0.0.0, and the only in-place fix is a firewall rule.
			// Recreating the cluster is the user's call.
			return Result{
				Status:  StatusInfo,
				Message: "cluster ports listen on all interfaces (0.0.0.0); ufw does not filter Docker's published ports",
				Hint:    "on a LAN or public host, drop them in the DOCKER-USER chain; or rebind (v0.19+ default: 127.0.0.1, plus docker0 on Linux) by recreating the cluster: obol stack export --file <f>, obol stack init --force, obol stack down, obol stack up, obol stack import <f> --cluster-only",
			}
		}
	}
	return ok("cluster ports bound to local addresses only")
}

// --- Tools --------------------------------------------------------------

func checkObolVersion(ctx context.Context, e *Env) Result {
	current := version.Version
	if current == "dev" || current == "" {
		return info("development build")
	}

	latest, err := update.CheckLatestRelease()
	if err != nil || latest == nil {
		return skip("couldn't reach GitHub to compare")
	}

	if tools.CompareVersions(strings.TrimPrefix(current, "v"), latest.Version) >= 0 {
		return ok(current + " (latest)")
	}

	method := update.CurrentInstallMethod(e.Cfg.BinDir)

	return warn(fmt.Sprintf("%s installed, %s available", current, latest.TagName),
		update.CLIUpgradeCommand(method, latest.TagName))
}

// checkStackVersion reports a stack not yet brought up by this CLI version:
// new defaults, charts and migrations only land on `obol stack up`.
func checkStackVersion(_ context.Context, e *Env) Result {
	if v := version.Short(); v == "" || v == "dev" {
		return info("development build")
	}

	stackVersion, skewed := stackversion.Skew(e.Cfg)
	switch {
	case skewed && stackVersion == "":
		return warn("last brought up by an earlier obol release", "obol stack up")
	case skewed:
		return warn(fmt.Sprintf("last brought up by obol %s, this is %s", stackVersion, version.Short()), "obol stack up")
	case stackVersion != "":
		return ok("brought up by obol " + stackVersion)
	default:
		return skip("no stack yet")
	}
}

func checkTools(ctx context.Context, e *Env) Result {
	statuses := tools.NewInstaller(e.Cfg.BinDir).Status()

	var missing, outdated, fine []string

	for _, s := range statuses {
		switch {
		case s.State == tools.StateMissing && s.Required:
			missing = append(missing, s.Name)
		case s.State == tools.StateOutdated && s.Source == tools.SourceManaged:
			outdated = append(outdated, fmt.Sprintf("%s %s→%s", s.Name, s.Installed, s.Wanted))
		case s.State != tools.StateMissing:
			fine = append(fine, s.Name)
		}
	}

	switch {
	case len(missing) > 0:
		return fixable(fail("missing: "+strings.Join(missing, ", "), "obol upgrade --tools-only"))
	case len(outdated) > 0:
		return warn("update available: "+strings.Join(outdated, ", "), "obol upgrade --tools-only")
	default:
		return ok(strings.Join(fine, ", ") + " at pinned versions")
	}
}

// --- Stack --------------------------------------------------------------

func checkCluster(ctx context.Context, e *Env) Result {
	id := readTrim(filepath.Join(e.Cfg.ConfigDir, ".stack-id"))
	if id == "" {
		return fail("no stack here ("+e.Cfg.ConfigDir+")", "obol stack init && obol stack up")
	}

	if _, err := e.Kubectl(ctx, "--request-timeout=5s", "get", "--raw", "/readyz"); err == nil {
		return ok("stack " + id + " running")
	}

	backend := readTrim(filepath.Join(e.Cfg.ConfigDir, ".stack-backend"))
	if backend != "" && backend != "k3d" {
		return warn("stack "+id+" isn't answering ("+backend+" backend)", "obol stack up")
	}

	running, exists := k3dClusterState(ctx, e, "obol-stack-"+id)

	switch {
	case running:
		return fixable(warn("stack "+id+" is running but the kubeconfig points at an old API port", "obol doctor --fix  (or obol stack up)"))
	case exists:
		return warn("stack "+id+" is stopped", "obol stack up")
	default:
		return fail("stack "+id+" has no cluster", "obol stack up")
	}
}

type k3dCluster struct {
	Name           string `json:"name"`
	ServersRunning int    `json:"serversRunning"`
}

func k3dClusterState(ctx context.Context, e *Env, name string) (running, exists bool) {
	out, err := e.Run(ctx, e.Cfg.ToolPath("k3d"), "cluster", "list", "-o", "json")
	if err != nil {
		return false, false
	}

	var clusters []k3dCluster
	if json.Unmarshal(out, &clusters) != nil {
		return false, false
	}

	for _, c := range clusters {
		if c.Name == name {
			return c.ServersRunning > 0, true
		}
	}

	return false, false
}

type nodeList struct {
	Items []struct {
		Metadata struct {
			Name string `json:"name"`
		} `json:"metadata"`
		Status struct {
			Conditions []struct {
				Type   string `json:"type"`
				Status string `json:"status"`
			} `json:"conditions"`
		} `json:"status"`
	} `json:"items"`
}

func checkNodes(ctx context.Context, e *Env) Result {
	out, err := e.Kubectl(ctx, "get", "nodes", "-o", "json")
	if err != nil {
		return warn("couldn't list nodes", "obol kubectl get nodes")
	}

	var nl nodeList
	if err := json.Unmarshal(out, &nl); err != nil || len(nl.Items) == 0 {
		return warn("no nodes reported", "obol kubectl get nodes")
	}

	var problems []string

	for _, n := range nl.Items {
		for _, c := range n.Status.Conditions {
			switch {
			case c.Type == "Ready" && c.Status != "True":
				problems = append(problems, n.Metadata.Name+" not Ready")
			case c.Type != "Ready" && strings.HasSuffix(c.Type, "Pressure") && c.Status == "True":
				problems = append(problems, n.Metadata.Name+" "+c.Type)
			}
		}
	}

	if len(problems) > 0 {
		return fail(strings.Join(problems, "; "), "free memory/disk for Docker, then: obol kubectl describe node")
	}

	return ok(fmt.Sprintf("%d node(s) Ready, no resource pressure", len(nl.Items)))
}

type podList struct {
	Items []pod `json:"items"`
}

type pod struct {
	Metadata struct {
		Name              string    `json:"name"`
		Namespace         string    `json:"namespace"`
		CreationTimestamp time.Time `json:"creationTimestamp"`
	} `json:"metadata"`
	Status struct {
		Phase             string            `json:"phase"`
		ContainerStatuses []containerStatus `json:"containerStatuses"`
	} `json:"status"`
}

type containerStatus struct {
	Ready        bool `json:"ready"`
	RestartCount int  `json:"restartCount"`
	State        struct {
		Waiting *struct {
			Reason string `json:"reason"`
		} `json:"waiting"`
	} `json:"state"`
}

// badWaiting reasons never resolve on their own.
var badWaiting = []string{"CrashLoopBackOff", "ImagePullBackOff", "ErrImagePull", "CreateContainerConfigError", "InvalidImageName"}

func checkPods(ctx context.Context, e *Env) Result {
	out, err := e.Kubectl(ctx, "get", "pods", "-A", "-o", "json")
	if err != nil {
		return warn("couldn't list pods", "obol kubectl get pods -A")
	}

	var pl podList
	if err := json.Unmarshal(out, &pl); err != nil {
		return warn("couldn't read pod list", "obol kubectl get pods -A")
	}

	problems, flapping := podProblems(pl.Items, time.Now())

	switch {
	case len(problems) > 0:
		first := problems[0]

		return fail(fmt.Sprintf("%d unhealthy: %s", len(problems), joinMax(problems, 4)),
			fmt.Sprintf("obol kubectl describe pod -n %s %s  (and: obol kubectl logs -n %s %s)", first.ns, first.name, first.ns, first.name))
	case len(flapping) > 0:
		return warn("restarting often: "+joinMax(flapping, 4), "obol kubectl logs --previous -n <namespace> <pod>")
	default:
		return ok(fmt.Sprintf("%d pods healthy", len(pl.Items)))
	}
}

type podIssue struct{ ns, name, reason string }

func (p podIssue) String() string { return p.ns + "/" + p.name + " (" + p.reason + ")" }

func podProblems(pods []pod, now time.Time) (problems []podIssue, flapping []podIssue) {
	for _, p := range pods {
		age := now.Sub(p.Metadata.CreationTimestamp)
		issue := podIssue{ns: p.Metadata.Namespace, name: p.Metadata.Name}

		if p.Status.Phase == "Succeeded" {
			continue
		}

		reason := ""
		restarts := 0
		ready := len(p.Status.ContainerStatuses) > 0

		for _, c := range p.Status.ContainerStatuses {
			restarts += c.RestartCount
			ready = ready && c.Ready

			if c.State.Waiting != nil && slices.Contains(badWaiting, c.State.Waiting.Reason) {
				reason = c.State.Waiting.Reason
			}
		}

		switch {
		case reason != "":
			issue.reason = reason
		case p.Status.Phase == "Failed" || p.Status.Phase == "Unknown":
			issue.reason = p.Status.Phase
		case p.Status.Phase == "Pending" && age > 3*time.Minute:
			issue.reason = "Pending " + age.Truncate(time.Minute).String()
		case p.Status.Phase == "Running" && !ready && age > 5*time.Minute:
			issue.reason = "not ready"
		}

		if issue.reason != "" {
			problems = append(problems, issue)
		} else if restarts >= 5 {
			issue.reason = fmt.Sprintf("%d restarts", restarts)
			flapping = append(flapping, issue)
		}
	}

	return problems, flapping
}

func joinMax[T fmt.Stringer](items []T, n int) string {
	parts := make([]string, 0, n)
	for i, it := range items {
		if i == n {
			parts = append(parts, fmt.Sprintf("+%d more", len(items)-n))
			break
		}

		parts = append(parts, it.String())
	}

	return strings.Join(parts, ", ")
}

type helmRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"`
}

func checkReleases(ctx context.Context, e *Env) Result {
	out, err := e.Run(ctx, e.Cfg.ToolPath("helm"), "--kubeconfig", e.kubeconfig(), "list", "-A", "-o", "json")
	if err != nil {
		return warn("couldn't list Helm releases", "obol helm list -A")
	}

	var rels []helmRelease
	if err := json.Unmarshal(out, &rels); err != nil {
		return warn("couldn't read Helm releases", "obol helm list -A")
	}

	var bad []string

	for _, r := range rels {
		if r.Status != "deployed" {
			bad = append(bad, fmt.Sprintf("%s/%s %s", r.Namespace, r.Name, r.Status))
		}
	}

	if len(bad) > 0 {
		return fail(strings.Join(bad, ", "), "obol stack up  (re-syncs every release)")
	}

	return ok(fmt.Sprintf("%d deployed", len(rels)))
}

// --- Services -----------------------------------------------------------

func checkModels(ctx context.Context, e *Env) Result {
	names, err := model.GetConfiguredModels(e.Cfg)
	if err != nil {
		return warn("couldn't read the LiteLLM model list", "obol model status")
	}

	var usable []string

	for _, n := range names {
		if !strings.HasPrefix(n, "paid/") {
			usable = append(usable, n)
		}
	}

	if len(usable) == 0 {
		return fail("no chat model configured; agents can't answer", "obol model setup")
	}

	return ok(fmt.Sprintf("%d configured, default %s", len(usable), usable[0]))
}

func checkRouterDrift(ctx context.Context, e *Env) Result {
	drift, err := model.CheckRouterDrift(e.Cfg)
	if err != nil {
		return skip("couldn't compare: " + err.Error())
	}

	if drift.Empty() {
		return ok("live router matches the config")
	}

	var parts []string
	if len(drift.Missing) > 0 {
		parts = append(parts, "not served: "+strings.Join(drift.Missing, ", "))
	}

	if len(drift.Extra) > 0 {
		parts = append(parts, "served but removed: "+strings.Join(drift.Extra, ", "))
	}

	return warn(strings.Join(parts, "; "), "obol kubectl rollout restart deployment/litellm -n llm")
}

func checkOllama(ctx context.Context, e *Env) Result {
	ms, err := model.ListOllamaModels()
	if err != nil {
		return info("not running (only needed for local models)")
	}

	pulled := fmt.Sprintf("%d model(s) pulled", len(ms))
	if r, decided := ollamaBind(ctx, e, pulled); decided {
		return r
	}

	return info("running, " + pulled)
}

// Swappable for tests.
var (
	ollamaGOOS      = runtime.GOOS
	ollamaDocker0IP = func() (string, error) { return defaults.BridgeInterfaceIP("docker0") }
	ollamaHostHasIP = hostHasIP
	ollamaGetenv    = os.Getenv
)

// hostHasIP reports whether ip is assigned to one of this host's interfaces.
func hostHasIP(ip string) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}

	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.String() == ip {
			return true
		}
	}

	return false
}

// ollamaBind judges where a Linux Ollama listens (macOS: Docker Desktop
// reaches the app's loopback default through host.docker.internal, so any
// bind works). obolup.sh binds Ollama to the Docker bridge (docker0) gateway
// address: k3d pods reach the host there (the llm/ollama Endpoints resolve
// host-gateway, which is the same address), and LAN hosts only with a
// deliberate static route (a bind is no firewall). A bind to
// every interface (OLLAMA_HOST=0.0.0.0, what older obolup.sh versions set)
// also serves anyone on the local network, and Ollama has no authentication.
// A loopback-only bind is unreachable from the k3d cluster.
func ollamaBind(ctx context.Context, e *Env, pulled string) (Result, bool) {
	if ollamaGOOS != "linux" {
		return Result{}, false
	}

	out, err := e.Run(ctx, "ss", "-Hltn", "sport = :11434")
	if err != nil {
		return Result{}, false
	}

	var addrs []string

	for line := range strings.SplitSeq(string(out), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 4 {
			continue
		}

		host, _, err := net.SplitHostPort(fields[3])
		if err != nil {
			continue
		}

		switch host {
		case "0.0.0.0", "*", "::":
			return warn("listening on all interfaces, so anyone on your network can use it (Ollama has no authentication)",
				"re-run obolup.sh with OBOL_INSTALL_OLLAMA=true to bind it to the Docker bridge only, "+
					"or limit port 11434: sudo ufw allow from 172.16.0.0/12 to any port 11434 proto tcp && sudo ufw deny 11434/tcp"), true
		}

		addrs = append(addrs, host)
	}

	if len(addrs) == 0 || e.Cfg == nil || defaults.DetectedBackendName(e.Cfg) == "k3s" {
		return Result{}, false
	}

	bridge := ollamaBridgeIP(ctx, e)
	loopbackOnly := true

	for _, a := range addrs {
		if a == bridge {
			r := ok(fmt.Sprintf("running on the Docker bridge only (%s:11434), %s", bridge, pulled))
			// obol finds the bridge by itself; the ollama CLI only with
			// OLLAMA_HOST.
			if ollamaGetenv("OLLAMA_HOST") == "" {
				r.Hint = "the ollama CLI needs: export OLLAMA_HOST=" + bridge + ":11434 (add it to your shell profile)"
			}

			return r, true
		}

		if ip := net.ParseIP(a); ip == nil || !ip.IsLoopback() {
			loopbackOnly = false
		}
	}

	// With rootless or remote Docker the bridge is not on this host and
	// obolup.sh deliberately keeps Ollama's loopback default.
	if loopbackOnly && ollamaHostHasIP(bridge) {
		return warn("listening on "+addrs[0]+" only, so the k3d cluster can't reach it",
			"bind it to the Docker bridge: re-run obolup.sh with OBOL_INSTALL_OLLAMA=true, or set OLLAMA_HOST="+bridge+":11434 for the ollama service"), true
	}

	return Result{}, false
}

// ollamaBridgeIP returns the Docker default bridge gateway, found the same
// way obolup.sh does: `docker network inspect bridge`, then the docker0
// interface, then Docker's default 172.17.0.1.
func ollamaBridgeIP(ctx context.Context, e *Env) string {
	if out, err := e.Run(ctx, "docker", "network", "inspect", "bridge", "--format", "{{range .IPAM.Config}}{{.Gateway}} {{end}}"); err == nil {
		for f := range strings.FieldsSeq(string(out)) {
			if ip := net.ParseIP(f); ip != nil && ip.To4() != nil {
				return ip.String()
			}
		}
	}

	if ip, err := ollamaDocker0IP(); err == nil && ip != "" {
		return ip
	}

	return "172.17.0.1"
}

func checkCABundle(ctx context.Context, e *Env) Result {
	out, err := e.Kubectl(ctx, "get", "configmap", "ca-certificates", "-n", "x402", "-o", `jsonpath={.data.ca-certificates\.crt}`)
	if err != nil || len(out) < 1024 {
		return fixable(fail("empty, so the x402 verifier can't reach the facilitator over TLS", "obol doctor --fix  (or obol stack up)"))
	}

	return ok(fmt.Sprintf("%d KiB of CAs", len(out)/1024))
}

// --- Tunnel -------------------------------------------------------------

func checkTunnel(ctx context.Context, e *Env) Result {
	rep, running, err := tunnel.Report(e.Cfg, e.Offline)
	if err != nil {
		return skip(err.Error())
	}

	where := rep.URL
	if rep.Hostname != "" {
		where = rep.Hostname
	}

	switch {
	case rep.Status == "dormant":
		return ok("quick tunnel dormant (starts on the first obol sell)")
	case !running:
		return fail("persistent tunnel "+where+" isn't running", "obol tunnel restart")
	case rep.TokenRejected:
		return fail("Cloudflare rejects the connector token (tunnel deleted or token rotated)",
			"copy the tunnel's token from the Cloudflare dashboard, then: obol tunnel setup <token> --hostname "+fallback(rep.Hostname, "<hostname>"))
	case rep.PublicHTTPStatus == 525:
		return fail(where+" returns 525: Cloudflare speaks TLS to a plain-HTTP origin",
			"in the dashboard, set the Public Hostname's Service to http://traefik.traefik.svc.cluster.local:80")
	case rep.Status == "active":
		msg := "active: " + where
		if rep.ActiveConnections > 0 {
			msg += fmt.Sprintf(" (%d connections)", rep.ActiveConnections)
		}

		return ok(msg)
	default:
		return warn(rep.Status+": "+where, "obol tunnel status --verbose; obol tunnel logs")
	}
}

func fallback(s, def string) string {
	if s == "" {
		return def
	}

	return s
}

// --- Wallets ------------------------------------------------------------

// checkWallets lists agent wallet addresses (public) so the operator knows
// what a backup must cover. Only the "address" field of a keystore or of the
// agent's wallet.json metadata is read. Each Hermes instance (the default
// agent included) is looked up by its keystore directory, then its
// wallet.json; a keystore directory this user cannot read (the remote-signer
// runs as UID 65532) is still reported as present.
func checkWallets(ctx context.Context, e *Env) Result {
	var entries []string

	seen := map[string]bool{}

	ids, _ := agentruntime.ListInstanceIDs(e.Cfg, agentruntime.Hermes)
	for _, id := range ids {
		seen[agentruntime.Namespace(agentruntime.Hermes, id)] = true

		if entry := hermesWalletEntry(e, id); entry != "" {
			entries = append(entries, entry)
		}
	}

	// Keystores of agents without a local instance dir (e.g. restored data).
	matches, _ := filepath.Glob(filepath.Join(e.Cfg.DataDir, "*", "remote-signer-keystores", "*.json"))
	for _, m := range matches {
		ns := filepath.Base(filepath.Dir(filepath.Dir(m)))
		if seen[ns] {
			continue
		}

		if a := keystoreAddress(m); a != "" {
			seen[ns] = true
			entries = append(entries, fmt.Sprintf("%s %s", strings.TrimPrefix(ns, "hermes-"), shortAddr(a)))
		}
	}

	subAgents := 0

	if e.ClusterUp() {
		if out, err := e.Kubectl(ctx, "get", "agents.obol.org", "-A", "-o", "jsonpath={.items[*].status.walletAddress}"); err == nil {
			subAgents = len(strings.Fields(string(out)))
		}
	}

	if len(entries) == 0 && subAgents == 0 {
		return info("none yet")
	}

	msg := strings.Join(entries, ", ")
	if subAgents > 0 {
		msg = strings.TrimPrefix(msg+fmt.Sprintf(", %d sub-agent wallet(s) held only in the cluster", subAgents), ", ")
	}

	r := info(msg)
	r.Fix = "back up: obol agent wallet backup --file <path>; sub-agents: obol stack export --file <path> (stack running)"

	return r
}

// hermesWalletEntry describes one Hermes instance's wallet as
// "<id> <short address>", "<id> wallet present (not readable by this user)",
// or "" when the instance has no wallet.
func hermesWalletEntry(e *Env, id string) string {
	dir := agentruntime.KeystoreVolumePath(e.Cfg, agentruntime.Hermes, id)

	matches, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, m := range matches {
		if a := keystoreAddress(m); a != "" {
			return fmt.Sprintf("%s %s", id, shortAddr(a))
		}
	}

	if a := keystoreAddress(filepath.Join(agentruntime.DeploymentPath(e.Cfg, agentruntime.Hermes, id), "wallet.json")); a != "" {
		return fmt.Sprintf("%s %s", id, shortAddr(a))
	}

	// Keystore files we could not read, or a directory we cannot list.
	unreadable := len(matches) > 0
	if fi, err := os.Stat(dir); err == nil && fi.IsDir() {
		if _, err := os.ReadDir(dir); err != nil {
			unreadable = true
		}
	}

	if unreadable {
		return id + " wallet present (not readable by this user)"
	}

	return ""
}

func keystoreAddress(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	var ks struct {
		Address string `json:"address"`
	}

	if json.NewDecoder(f).Decode(&ks) != nil || ks.Address == "" {
		return ""
	}

	return "0x" + strings.TrimPrefix(ks.Address, "0x")
}

func shortAddr(a string) string {
	if len(a) < 12 {
		return a
	}

	return a[:6] + "…" + a[len(a)-4:]
}

func readTrim(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}

	return strings.TrimSpace(string(data))
}
