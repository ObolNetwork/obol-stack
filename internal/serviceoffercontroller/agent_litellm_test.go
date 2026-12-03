package serviceoffercontroller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/monetizeapi"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func litellmTestAgent() *monetizeapi.Agent {
	return &monetizeapi.Agent{
		TypeMeta:   metav1.TypeMeta{APIVersion: "obol.org/v1alpha1", Kind: "Agent"},           //nolint:modernize // explicit for readability
		ObjectMeta: metav1.ObjectMeta{Name: "quant", Namespace: "agent-quant", Generation: 1}, //nolint:modernize // explicit for readability
		Spec:       monetizeapi.AgentSpec{Runtime: "hermes", Model: "qwen3.5:9b"},
	}
}

func reconcileTwice(t *testing.T, c *Controller, key string) {
	t.Helper()
	for i := range 2 {
		if err := c.reconcileAgent(context.Background(), key); err != nil {
			t.Fatalf("reconcileAgent pass %d: %v", i, err)
		}
	}
}

func clientsData(t *testing.T, c *Controller) map[string]string {
	t.Helper()
	cm, err := c.configMaps.Namespace(litellmNamespace).Get(context.Background(), litellmClientsConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get litellm-clients: %v", err)
	}
	data, _, _ := unstructured.NestedStringMap(cm.Object, "data")
	return data
}

func clientEntry(t *testing.T, c *Controller, key string) (litellmClientEntry, bool) {
	t.Helper()
	raw, ok := clientsData(t, c)[key]
	if !ok {
		return litellmClientEntry{}, false
	}
	var entry litellmClientEntry
	if err := json.Unmarshal([]byte(raw), &entry); err != nil {
		t.Fatalf("parse %s: %v", key, err)
	}
	return entry, true
}

func agentToken(t *testing.T, c *Controller, ns string) string {
	t.Helper()
	secret, err := c.client.Resource(monetizeapi.SecretGVR).Namespace(ns).Get(context.Background(), litellmClientSecret, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get litellm-client: %v", err)
	}
	return secretValue(secret, litellmClientTokenKey)
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// The sub-agent gets its own token, registered for its pinned model only,
// and that token (never the master key, which the controller no longer
// reads for agents) is what Hermes is configured with.
func TestReconcileAgent_MintsAndRegistersLiteLLMToken(t *testing.T) {
	agent := litellmTestAgent()
	other := litellmClientsObject(t)
	other.Object["data"] = map[string]any{"hermes-obol-agent.json": `{"alias":"hermes-obol-agent"}`}
	c := newProvisioningTestController(t, agent, other)

	reconcileTwice(t, c, "agent-quant/quant")

	token := agentToken(t, c, "agent-quant")
	if len(token) < 32 {
		t.Fatalf("token %q too short", token)
	}
	entry, ok := clientEntry(t, c, "agent-agent-quant.json")
	if !ok {
		t.Fatalf("no registration; data = %v", clientsData(t, c))
	}
	want := litellmClientEntry{Alias: "agent-quant", TokenSHA256: sha256Hex(token), Models: []string{"qwen3.5:9b"}}
	if !reflect.DeepEqual(entry, want) {
		t.Fatalf("entry = %+v, want %+v", entry, want)
	}
	if strings.Contains(clientsData(t, c)["agent-agent-quant.json"], token) {
		t.Fatal("registration carries the raw token")
	}
	if got := clientsData(t, c)["hermes-obol-agent.json"]; got != `{"alias":"hermes-obol-agent"}` {
		t.Fatalf("another writer's key changed: %q", got)
	}

	cm, err := c.configMaps.Namespace("agent-quant").Get(context.Background(), hermesConfigMap, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, _ := unstructured.NestedString(cm.Object, "data", "config.yaml")
	if !strings.Contains(cfg, `api_key: "`+token+`"`) {
		t.Fatalf("hermes-config does not carry the agent token:\n%s", cfg)
	}
}

func TestReconcileAgent_LiteLLMTokenPreservedAndModelFollowed(t *testing.T) {
	agent := litellmTestAgent()
	c := newProvisioningTestController(t, agent, litellmClientsObject(t), litellmClientSecretObject(t, agent, "existing-token"))

	reconcileTwice(t, c, "agent-quant/quant")
	if got := agentToken(t, c, "agent-quant"); got != "existing-token" {
		t.Fatalf("token rotated to %q", got)
	}

	// Registration lost (e.g. ConfigMap recreated) and model changed.
	raw, err := c.agents.Namespace("agent-quant").Get(context.Background(), "quant", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(raw.Object, "paid/qwen3.6", "spec", "model")
	if _, err := c.agents.Namespace("agent-quant").Update(context.Background(), raw, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := c.unregisterLiteLLMClient(context.Background(), "agent-quant"); err != nil {
		t.Fatal(err)
	}

	if err := c.reconcileAgent(context.Background(), "agent-quant/quant"); err != nil {
		t.Fatal(err)
	}
	entry, ok := clientEntry(t, c, "agent-agent-quant.json")
	if !ok || entry.TokenSHA256 != sha256Hex("existing-token") || !reflect.DeepEqual(entry.Models, []string{"paid/qwen3.6"}) {
		t.Fatalf("entry = %+v (found %v), want existing token for paid/qwen3.6", entry, ok)
	}
}

func TestReconcileAgent_MissingClientsConfigMapIsProvisionError(t *testing.T) {
	agent := litellmTestAgent()
	c := newProvisioningTestController(t, agent)

	if err := c.reconcileAgent(context.Background(), "agent-quant/quant"); err != nil {
		t.Fatalf("finalizer pass: %v", err)
	}
	err := c.reconcileAgent(context.Background(), "agent-quant/quant")
	if err == nil || !strings.Contains(err.Error(), litellmClientsConfigMap) {
		t.Fatalf("err = %v, want missing litellm-clients", err)
	}
	if resourceExists(t, c, "configmaps", "agent-quant", hermesConfigMap) {
		t.Fatal("hermes-config rendered without a registered token")
	}
}

func TestReconcileAgent_OtherProviderGetsNoLiteLLMToken(t *testing.T) {
	agent := litellmTestAgent()
	agent.Spec.ModelProvider = "anthropic"
	stale := litellmClientsObject(t)
	stale.Object["data"] = map[string]any{"agent-agent-quant.json": `{"alias":"agent-quant"}`}
	c := newProvisioningTestController(t, agent, stale)

	reconcileTwice(t, c, "agent-quant/quant")

	if _, ok := clientEntry(t, c, "agent-agent-quant.json"); ok {
		t.Fatal("stale registration kept for an agent that no longer uses the cluster LiteLLM")
	}
	if resourceExists(t, c, "secrets", "agent-quant", litellmClientSecret) {
		t.Fatal("token minted for an agent on another provider")
	}
}

func TestTearDownAgent_RevokesLiteLLMToken(t *testing.T) {
	agent := litellmTestAgent()
	c := newProvisioningTestController(t, agent, litellmClientsObject(t))
	reconcileTwice(t, c, "agent-quant/quant")
	if _, ok := clientEntry(t, c, "agent-agent-quant.json"); !ok {
		t.Fatal("not registered before teardown")
	}

	if err := c.tearDownAgent(context.Background(), agent); err != nil {
		t.Fatalf("tearDownAgent: %v", err)
	}
	if _, ok := clientEntry(t, c, "agent-agent-quant.json"); ok {
		t.Fatal("registration survived teardown")
	}
	if resourceExists(t, c, "secrets", "agent-quant", litellmClientSecret) {
		t.Fatal("litellm-client Secret survived teardown")
	}
	// Idempotent.
	if err := c.tearDownAgent(context.Background(), agent); err != nil {
		t.Fatalf("second tearDownAgent: %v", err)
	}
}
