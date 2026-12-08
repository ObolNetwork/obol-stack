package serviceoffercontroller

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/monetizeapi"
)

// fakeLiteLLM answers GET /v1/models: 401 until accept is set, then 200.
func fakeLiteLLM(t *testing.T, accept *atomic.Bool, seenAuth *atomic.Value) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/models" || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		seenAuth.Store(r.Header.Get("Authorization"))
		if !accept.Load() {
			http.Error(w, "invalid API key", http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLiteLLMAcceptsToken(t *testing.T) {
	var accept atomic.Bool
	var seen atomic.Value
	srv := fakeLiteLLM(t, &accept, &seen)
	c := &Controller{httpClient: &http.Client{Timeout: time.Second}, litellmURLOverride: srv.URL}

	if c.liteLLMAcceptsToken(context.Background(), "tok-1") {
		t.Fatal("accepted while LiteLLM answers 401")
	}
	if got, _ := seen.Load().(string); got != "Bearer tok-1" {
		t.Fatalf("Authorization = %q, want the agent's token", got)
	}
	accept.Store(true)
	if !c.liteLLMAcceptsToken(context.Background(), "tok-1") {
		t.Fatal("not accepted once LiteLLM answers 200")
	}
}

// A new sub-agent waits (no hermes-config, no Deployment) until LiteLLM
// accepts its key, then provisions on the next reconcile.
func TestReconcileAgent_WaitsForLiteLLMToAcceptTheKey(t *testing.T) {
	oldDelay := agentReadinessRequeueDelay
	agentReadinessRequeueDelay = 0
	defer func() { agentReadinessRequeueDelay = oldDelay }()

	agent := &monetizeapi.Agent{
		APIVersion: "obol.org/v1alpha1",
		Kind:       "Agent",
		Name:       "quant",
		Namespace:  "agent-quant",
		Spec:       monetizeapi.AgentSpec{Runtime: "hermes", Model: "qwen3.5:9b"},
	}
	c := newProvisioningTestController(t, agent, litellmClientsObject(t))
	var accept atomic.Bool
	var seen atomic.Value
	srv := fakeLiteLLM(t, &accept, &seen)
	c.httpClient = &http.Client{Timeout: time.Second}
	c.litellmURLOverride = srv.URL

	ctx := context.Background()
	if err := c.reconcileAgent(ctx, "agent-quant/quant"); err != nil { // finalizer pass
		t.Fatalf("reconcile (finalizer): %v", err)
	}
	if err := c.reconcileAgent(ctx, "agent-quant/quant"); err != nil {
		t.Fatalf("reconcile (waiting): %v", err)
	}
	cond := agentCondition(t, getAgent(t, c, "agent-quant", "quant"), agentConditionProvisioned)
	if cond.Reason != "WaitingForLLMKey" {
		t.Fatalf("Provisioned reason = %q, want WaitingForLLMKey", cond.Reason)
	}
	if resourceExists(t, c, "configmaps", "agent-quant", "hermes-config") ||
		resourceExists(t, c, "deployments", "agent-quant", "hermes") {
		t.Fatal("rendered the agent before LiteLLM accepted its key")
	}
	if got, _ := seen.Load().(string); !strings.HasPrefix(got, "Bearer ") || strings.Contains(got, "sk-obol-") {
		t.Fatalf("probe did not use the agent's own token: %q", got)
	}
	if key, _ := c.agentQueue.Get(); key != "agent-quant/quant" {
		t.Fatalf("requeued %q, want agent-quant/quant", key)
	} else {
		c.agentQueue.Done(key)
	}

	accept.Store(true)
	if err := c.reconcileAgent(ctx, "agent-quant/quant"); err != nil {
		t.Fatalf("reconcile (accepted): %v", err)
	}
	if !resourceExists(t, c, "configmaps", "agent-quant", "hermes-config") {
		t.Fatal("hermes-config not applied once LiteLLM accepted the key")
	}
}
