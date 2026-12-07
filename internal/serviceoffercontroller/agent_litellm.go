package serviceoffercontroller

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/ObolNetwork/obol-stack/internal/monetizeapi"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

// Per-agent LiteLLM tokens (LiteLLM's custom_auth hook, base/files/obol_auth.py
// in the embedded infrastructure). A sub-agent never sees the master key: it
// gets its own token, stored in Secret litellm-client in its namespace and
// registered in ConfigMap llm/litellm-clients with only its pinned model, so
// a prompt-injected sub-agent cannot use another model, paid/* (the
// operator's pre-signed vouchers) or LiteLLM's management API.
const (
	litellmNamespace        = "llm"
	litellmClientsConfigMap = "litellm-clients"
	litellmClientSecret     = "litellm-client"
	litellmClientTokenKey   = "token"
)

// litellmClientKey is the agent's data key in litellm-clients. Host-managed
// Hermes agents use "hermes-<id>.json", so the prefixes never collide.
func litellmClientKey(namespace string) string {
	return "agent-" + namespace + ".json"
}

// litellmClientEntry is one registration, as the hook reads it.
type litellmClientEntry struct {
	Alias       string   `json:"alias"`
	TokenSHA256 string   `json:"token_sha256"`
	Models      []string `json:"models"`
}

func litellmClientEntryJSON(alias, token string, models []string) (string, error) {
	sum := sha256.Sum256([]byte(token))
	raw, err := json.Marshal(litellmClientEntry{
		Alias:       alias,
		TokenSHA256: hex.EncodeToString(sum[:]),
		Models:      models,
	})
	return string(raw), err
}

// usesClusterLiteLLM reports whether the agent's Hermes routes inference
// through the cluster LiteLLM (renderHermesConfig's custom provider).
func usesClusterLiteLLM(agent *monetizeapi.Agent) bool {
	return agent.Spec.ModelProvider == "" || agent.Spec.ModelProvider == "custom"
}

// ensureLiteLLMClient returns the agent's LiteLLM token, minting Secret
// litellm-client on first use (preserved afterwards, like the API server
// token), and registers it in llm/litellm-clients for the agent's pinned
// model. Registration runs on every reconcile: the ConfigMap can come back
// empty (cluster recreate, import) and the pinned model can change. An agent
// on another provider gets no token and loses any registration.
func (c *Controller) ensureLiteLLMClient(ctx context.Context, agent *monetizeapi.Agent) (string, error) {
	if !usesClusterLiteLLM(agent) {
		return "", c.unregisterLiteLLMClient(ctx, agent.Namespace)
	}

	token, err := c.ensureLiteLLMClientToken(ctx, agent)
	if err != nil {
		return "", fmt.Errorf("ensure LiteLLM client token: %w", err)
	}

	entry, err := litellmClientEntryJSON(agent.Namespace, token, []string{agent.EffectiveModel()})
	if err != nil {
		return "", err
	}
	if err := c.setLiteLLMClientEntry(ctx, litellmClientKey(agent.Namespace), &entry); err != nil {
		return "", fmt.Errorf("register LiteLLM client: %w", err)
	}

	return token, nil
}

func (c *Controller) ensureLiteLLMClientToken(ctx context.Context, agent *monetizeapi.Agent) (string, error) {
	secrets := c.client.Resource(monetizeapi.SecretGVR).Namespace(agent.Namespace)

	existing, err := secrets.Get(ctx, litellmClientSecret, metav1.GetOptions{})
	switch {
	case err == nil:
		if token := secretValue(existing, litellmClientTokenKey); token != "" {
			return token, nil
		}
		// Unusable Secret. The controller never updates agent Secrets
		// (create-only, see isCreateOnlyKind), so replace it.
		if err := secrets.Delete(ctx, litellmClientSecret, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return "", err
		}
	case !apierrors.IsNotFound(err):
		return "", err
	}

	token, err := generateAPIKey()
	if err != nil {
		return "", err
	}

	obj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&corev1.Secret{
		TypeMeta: metav1.TypeMeta{APIVersion: "v1", Kind: "Secret"}, //nolint:goconst,modernize // Kubernetes kind; explicit embedded field
		ObjectMeta: metav1.ObjectMeta{ //nolint:modernize // explicit embedded field
			Name:      litellmClientSecret,
			Namespace: agent.Namespace,
			Labels:    agentLabels(agent.Name),
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{litellmClientTokenKey: []byte(token)},
	})
	if err != nil {
		return "", err
	}
	secret := &unstructured.Unstructured{Object: obj}
	if _, err := secrets.Create(ctx, secret, metav1.CreateOptions{FieldManager: controllerFieldManager}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", err
		}
		// Lost a race with a concurrent reconcile: use the winner's token.
		existing, err := secrets.Get(ctx, litellmClientSecret, metav1.GetOptions{})
		if err != nil {
			return "", err
		}
		if token := secretValue(existing, litellmClientTokenKey); token != "" {
			return token, nil
		}
		return "", fmt.Errorf("secret %s/%s has no %s", agent.Namespace, litellmClientSecret, litellmClientTokenKey)
	}

	return token, nil
}

// setLiteLLMClientEntry writes (entry != nil) or removes (nil) one data key
// of llm/litellm-clients with a JSON merge patch, so other writers' keys are
// never touched. No-op when the key already holds that value.
func (c *Controller) setLiteLLMClientEntry(ctx context.Context, key string, entry *string) error {
	cms := c.configMaps.Namespace(litellmNamespace)

	cm, err := cms.Get(ctx, litellmClientsConfigMap, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) && entry == nil {
			return nil
		}
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("ConfigMap %s/%s not found (base chart older than this controller? run obol stack up)", litellmNamespace, litellmClientsConfigMap)
		}
		return err
	}

	current, found, _ := unstructured.NestedString(cm.Object, "data", key)
	if (entry == nil && !found) || (entry != nil && found && current == *entry) {
		return nil
	}

	var value any
	if entry != nil {
		value = *entry
	}
	patch, err := json.Marshal(map[string]any{"data": map[string]any{key: value}}) //nolint:goconst // ConfigMap field name
	if err != nil {
		return err
	}
	_, err = cms.Patch(ctx, litellmClientsConfigMap, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: controllerFieldManager})
	return err
}

func (c *Controller) unregisterLiteLLMClient(ctx context.Context, namespace string) error {
	return c.setLiteLLMClientEntry(ctx, litellmClientKey(namespace), nil)
}

func secretValue(secret *unstructured.Unstructured, key string) string {
	encoded, found, err := unstructured.NestedString(secret.Object, "data", key)
	if err != nil || !found || encoded == "" {
		return ""
	}
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return ""
	}
	return string(decoded)
}

// errLiteLLMKeyPending: the agent's LiteLLM token is registered but LiteLLM
// does not accept it yet (the litellm-clients ConfigMap volume refreshes on
// kubelet's sync loop, up to a minute or so). reconcileAgent requeues
// instead of rendering a config Hermes would only get 401s with.
var errLiteLLMKeyPending = errors.New("waiting for LiteLLM to accept the agent's key")

// liteLLMAcceptsToken asks LiteLLM whether token authenticates
// (GET /v1/models, which the custom_auth hook allows for client tokens).
func (c *Controller) liteLLMAcceptsToken(ctx context.Context, token string) bool {
	if c.httpClient == nil {
		return true // unit tests without an HTTP seam
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.litellmBaseURL("llm")+"/v1/models", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}
