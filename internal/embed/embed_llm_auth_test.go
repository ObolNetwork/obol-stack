package embed

import (
	"io/fs"
	"strings"
	"testing"
)

const liteLLMAuthHook = "base/files/obol_auth.py"

// The per-caller key hook has one source (base/files/obol_auth.py), shipped
// verbatim by the litellm-auth ConfigMap and copied next to config.yaml by
// the init container, where `custom_auth: obol_auth.user_api_key_auth`
// resolves it.
func TestLiteLLMAuthHookShippedFromSingleSource(t *testing.T) {
	hook, err := ReadInfrastructureFile(liteLLMAuthHook)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(hook), "async def user_api_key_auth(request: Request, api_key: str)") {
		t.Fatal("hook does not define user_api_key_auth(request, api_key)")
	}
	// CopyDefaults substitutes {{PLACEHOLDER}}s in every file and Helm
	// would choke on template actions in a value: keep the hook free of them.
	if strings.Contains(string(hook), "{{") {
		t.Fatal("hook contains '{{', which placeholder substitution or Helm would mangle")
	}

	err = fs.WalkDir(infrastructureFS, "infrastructure", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || p == "infrastructure/"+liteLLMAuthHook {
			return err
		}
		data, err := infrastructureFS.ReadFile(p)
		if err != nil {
			return err
		}
		if strings.Contains(string(data), "def user_api_key_auth") {
			t.Errorf("%s carries a second copy of the auth hook", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	tmpl, err := ReadInfrastructureFile("base/templates/llm.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"  obol_auth.py: |\n{{ .Files.Get \"files/obol_auth.py\" | indent 4 }}\n",
		"checksum/litellm-auth: '{{ .Files.Get \"files/obol_auth.py\" | sha256sum }}'",
	} {
		if !strings.Contains(string(tmpl), want) {
			t.Errorf("llm.yaml missing %q", want)
		}
	}
}

func TestLiteLLMDeploymentLoadsAuthHookAndLiveClients(t *testing.T) {
	cm := findNamedDoc(t, "base/templates/llm.yaml", "ConfigMap", "litellm-auth")
	if _, ok := nested(cm, "data").(map[string]any)["obol_auth.py"]; !ok {
		t.Fatal("litellm-auth has no obol_auth.py key")
	}

	clients := findNamedDoc(t, "base/templates/llm.yaml", "ConfigMap", "litellm-clients")
	if _, ok := clients["data"]; ok {
		t.Fatal("litellm-clients must render no data field: Helm would own (and prune) the writers' keys")
	}
	if got := nested(clients, "metadata", "annotations", "helm.sh/resource-policy"); got != "keep" {
		t.Fatalf("litellm-clients resource-policy = %v, want keep", got)
	}

	dep := findNamedDoc(t, "base/templates/llm.yaml", "Deployment", "litellm")
	spec := nested(dep, "spec", "template", "spec").(map[string]any)

	volumes := map[string]map[string]any{}
	for _, v := range spec["volumes"].([]any) {
		vol := v.(map[string]any)
		volumes[vol["name"].(string)] = vol
	}
	if got := nested(volumes["litellm-auth"], "configMap", "name"); got != "litellm-auth" {
		t.Fatalf("litellm-auth volume = %v", volumes["litellm-auth"])
	}
	if got := nested(volumes["litellm-clients"], "configMap", "name"); got != "litellm-clients" {
		t.Fatalf("litellm-clients volume = %v", volumes["litellm-clients"])
	}
	if nested(volumes["litellm-clients"], "configMap", "items") != nil {
		t.Fatal("litellm-clients volume must project every key (no items list)")
	}

	initC := spec["initContainers"].([]any)[0].(map[string]any)
	script := strings.Join(toStrings(initC["args"]), "\n")
	for _, want := range []string{"/auth-src/obol_auth.py", "/config/obol_auth.py", "/config/config.yaml"} {
		if !strings.Contains(script, want) {
			t.Errorf("init container script does not copy %s:\n%s", want, script)
		}
	}
	if !hasMount(initC, "litellm-auth", "/auth-src") {
		t.Error("init container does not mount litellm-auth at /auth-src")
	}

	var main map[string]any
	for _, c := range spec["containers"].([]any) {
		if c.(map[string]any)["name"] == "litellm" {
			main = c.(map[string]any)
		}
	}
	if !hasMount(main, "litellm-config-work", "/etc/litellm") {
		t.Error("litellm does not load config (and the hook) from /etc/litellm")
	}
	// Live mount, so registrations reach the running hook without a restart.
	if !hasMount(main, "litellm-clients", "/etc/litellm-clients") {
		t.Error("litellm-clients is not mounted at /etc/litellm-clients in the litellm container")
	}
	if hasMount(initC, "litellm-clients", "") {
		t.Error("litellm-clients must not be copied by the init container")
	}
	env := map[string]any{}
	for _, e := range main["env"].([]any) {
		env[e.(map[string]any)["name"].(string)] = e.(map[string]any)["value"]
	}
	if env["OBOL_LITELLM_CLIENTS_DIR"] != "/etc/litellm-clients" {
		t.Errorf("OBOL_LITELLM_CLIENTS_DIR = %v", env["OBOL_LITELLM_CLIENTS_DIR"])
	}
}

func hasMount(container map[string]any, volume, path string) bool {
	mounts, _ := container["volumeMounts"].([]any)
	for _, m := range mounts {
		mount := m.(map[string]any)
		if mount["name"] == volume && (path == "" || mount["mountPath"] == path) {
			return true
		}
	}
	return false
}

func toStrings(v any) []string {
	items, _ := v.([]any)
	out := make([]string, 0, len(items))
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
