package serviceoffercontroller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/ObolNetwork/obol-stack/internal/monetizeapi"
	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const purchaseRequestFinalizer = "obol.org/purchase-finalizer"

// ── PurchaseRequest reconciler ──────────────────────────────────────────────

func (c *Controller) reconcilePurchase(ctx context.Context, key string) error {
	ns, name, _ := strings.Cut(key, "/")

	raw, err := c.dynClient.Resource(monetizeapi.PurchaseRequestGVR).Namespace(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil // deleted
	}

	var pr monetizeapi.PurchaseRequest
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(raw.Object, &pr); err != nil {
		return fmt.Errorf("unmarshal PurchaseRequest: %w", err)
	}

	// Add finalizer if missing.
	if !slices.Contains(raw.GetFinalizers(), purchaseRequestFinalizer) {
		patched := raw.DeepCopy()
		patched.SetFinalizers(append(patched.GetFinalizers(), purchaseRequestFinalizer))
		if _, err := c.dynClient.Resource(monetizeapi.PurchaseRequestGVR).Namespace(ns).Update(ctx, patched, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("add finalizer: %w", err)
		}
		return nil
	}

	// Handle deletion.
	if raw.GetDeletionTimestamp() != nil {
		return c.reconcileDeletingPurchase(ctx, &pr, raw)
	}

	status := pr.Status
	if pr.Status.ObservedGeneration != pr.Generation {
		status = monetizeapi.PurchaseRequestStatus{}
	}
	status.ObservedGeneration = pr.Generation
	status.Conditions = append([]monetizeapi.Condition{}, status.Conditions...)

	// Stage 1: Probe
	if !purchaseConditionIsTrue(status.Conditions, "Probed") {
		if err := c.reconcilePurchaseProbe(ctx, &status, &pr); err != nil {
			log.Printf("purchase %s/%s: probe failed: %v", ns, name, err)
		}
	}

	// Stage 2: Load auths
	if purchaseConditionIsTrue(status.Conditions, "Probed") && !purchaseConditionIsTrue(status.Conditions, "AuthsLoaded") {
		if err := c.reconcilePurchaseLoadAuths(ctx, &status, &pr); err != nil {
			log.Printf("purchase %s/%s: load auths failed: %v", ns, name, err)
		}
	}

	// Stage 3: Configure sidecar
	if purchaseConditionIsTrue(status.Conditions, "AuthsLoaded") && !purchaseConditionIsTrue(status.Conditions, "Configured") {
		if err := c.reconcilePurchaseConfigure(ctx, &status, &pr); err != nil {
			log.Printf("purchase %s/%s: configure failed: %v", ns, name, err)
		}
	}

	// Stage 4: Verify sidecar loaded
	if purchaseConditionIsTrue(status.Conditions, "Configured") {
		c.reconcilePurchaseReady(ctx, &status, &pr)
	}

	if err := c.updatePurchaseStatus(ctx, raw, &status); err != nil {
		return err
	}

	if purchaseConditionIsTrue(status.Conditions, "Configured") {
		// Poll configured purchases continuously so status tracks live sidecar
		// counters after spend, and so new auth pools can converge after reloads.
		c.purchaseQueue.AddAfter(key, 5*time.Second)
	}
	return nil
}

// isSidecarUpstreamGone reports whether a checkBuyerStatus error means the
// x402-buyer sidecar no longer lists the upstream at all. That is the signal
// that a delete-drain is complete: there is nothing left for the sidecar to
// consume. It is deliberately a string match on the error checkBuyerStatus
// returns (purchase_helpers.go) so both the entry switch and the terminal
// cleanup check in reconcileDeletingPurchase agree on what "drained" means.
func isSidecarUpstreamGone(err error) bool {
	return err != nil && strings.Contains(err.Error(), "not found in sidecar status")
}

func (c *Controller) reconcileDeletingPurchase(ctx context.Context, pr *monetizeapi.PurchaseRequest, raw *unstructured.Unstructured) error {
	buyerNS := pr.EffectiveBuyerNamespace()
	status := pr.Status
	status.ObservedGeneration = pr.Generation

	remaining, spent, err := c.checkBuyerStatus(ctx, buyerNS, pr.Name)
	switch {
	case err == nil:
		status.Remaining = remaining
		status.Spent = spent
	case isSidecarUpstreamGone(err):
		// The sidecar no longer reports this upstream. That deleted-upstream
		// signal IS the drain-done signal: collapse Remaining to 0 so cleanup
		// and finalizer removal proceed below. Without this case, a Configured
		// purchase with Remaining>0 fell through to the next case, kept
		// Remaining>0, and requeued every 5s forever — stranding the CR in
		// Terminating until its finalizer was force-removed by hand. The
		// terminal not-found check at the end of this function already treats
		// the same signal as drain-complete; this keeps the entry switch
		// consistent with it.
		status.Remaining = 0
	case purchaseConditionIsTrue(status.Conditions, "Configured") && status.Remaining > 0:
		log.Printf("purchase %s/%s: delete drain waiting for sidecar status: %v", pr.Namespace, pr.Name, err)
	default:
		status.Remaining = 0
	}

	if status.Remaining > 0 {
		setPurchaseCondition(
			&status.Conditions,
			"Deleting",
			"True",
			"Draining",
			fmt.Sprintf("Delete requested; keeping paid/%s active until %d remaining auths are consumed", pr.Spec.Model, status.Remaining),
		)
		if err := c.updatePurchaseStatus(ctx, raw, &status); err != nil {
			return err
		}
		c.purchaseQueue.AddAfter(pr.Namespace+"/"+pr.Name, 5*time.Second)
		return nil
	}

	if c.findOtherActivePurchaseForModel(pr.Namespace, pr.Name, pr.Spec.Model) == nil {
		c.removeLiteLLMModelEntry(ctx, buyerNS, "paid/"+pr.Spec.Model)
	}
	c.removeBuyerUpstream(ctx, buyerNS, pr.Name)
	c.triggerBuyerRemove(ctx, buyerNS, pr.Name)
	c.triggerBuyerReload(ctx, buyerNS)

	if _, _, err := c.checkBuyerStatus(ctx, buyerNS, pr.Name); err == nil {
		setPurchaseCondition(
			&status.Conditions,
			"Deleting",
			"True",
			"RuntimeCleanupPending",
			fmt.Sprintf("Delete requested; waiting for x402-buyer to drop %s from live status", pr.Name),
		)
		if err := c.updatePurchaseStatus(ctx, raw, &status); err != nil {
			return err
		}
		c.purchaseQueue.AddAfter(pr.Namespace+"/"+pr.Name, 5*time.Second)
		return nil
	} else if !isSidecarUpstreamGone(err) {
		setPurchaseCondition(
			&status.Conditions,
			"Deleting",
			"True",
			"RuntimeCleanupPending",
			fmt.Sprintf("Delete requested; waiting for x402-buyer cleanup: %v", err),
		)
		if err := c.updatePurchaseStatus(ctx, raw, &status); err != nil {
			return err
		}
		c.purchaseQueue.AddAfter(pr.Namespace+"/"+pr.Name, 5*time.Second)
		return nil
	}

	patched := raw.DeepCopy()
	fins := patched.GetFinalizers()
	filtered := fins[:0]
	for _, f := range fins {
		if f != purchaseRequestFinalizer {
			filtered = append(filtered, f)
		}
	}
	patched.SetFinalizers(filtered)
	_, err = c.dynClient.Resource(monetizeapi.PurchaseRequestGVR).Namespace(pr.Namespace).Update(ctx, patched, metav1.UpdateOptions{})
	return err
}

// ── Stage 1: Probe ──────────────────────────────────────────────────────────

func validatePurchaseProbeEndpoint(raw string) error {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("invalid endpoint URL: %w", err)
	}
	if u.Scheme != httpSchemeName && u.Scheme != "https" {
		return errors.New("endpoint scheme must be http or https")
	}
	if u.User != nil {
		return errors.New("endpoint must not include userinfo credentials")
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return errors.New("endpoint missing hostname")
	}
	if addr, parseErr := netip.ParseAddr(host); parseErr == nil {
		addr = addr.Unmap()
		if addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
			return fmt.Errorf("endpoint IP %s is not allowed", addr)
		}
	}
	// Block internal cluster services except Traefik and x402-verifier (which
	// serve legitimate in-cluster ServiceOffer routes in smoke/self-buy flows).
	if strings.HasSuffix(host, ".svc") || strings.HasSuffix(host, ".svc.cluster.local") {
		if !strings.HasPrefix(host, "traefik.traefik.") && !strings.HasPrefix(host, "x402-verifier.x402.") {
			return fmt.Errorf("cluster-internal service %q cannot be probed as a PurchaseRequest seller", host)
		}
	}
	if host == "kubernetes" || strings.HasPrefix(host, "kubernetes.default") || strings.Contains(host, "remote-signer") || strings.Contains(host, "x402-buyer") {
		return fmt.Errorf("protected endpoint host %q is forbidden", host)
	}
	return nil
}

func (c *Controller) reconcilePurchaseProbe(ctx context.Context, status *monetizeapi.PurchaseRequestStatus, pr *monetizeapi.PurchaseRequest) error {
	if err := validatePurchaseProbeEndpoint(pr.Spec.Endpoint); err != nil {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "ForbiddenEndpoint", err.Error())
		return err
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	body := `{"model":"probe","messages":[{"role":"user","content":"probe"}],"max_tokens":1}`
	req, err := http.NewRequestWithContext(ctx, "POST", pr.Spec.Endpoint, strings.NewReader(body))
	if err != nil {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "ProbeError", err.Error())
		return err
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "ProbeError", err.Error())
		return err
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))

	if resp.StatusCode != http.StatusPaymentRequired {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "NotPaymentGated",
			fmt.Sprintf("expected 402, got %d", resp.StatusCode))
		return fmt.Errorf("expected 402, got %d", resp.StatusCode)
	}

	var pricing struct {
		Accepts []struct {
			PayTo             string `json:"payTo"`
			MaxAmountRequired string `json:"maxAmountRequired"`
			Amount            string `json:"amount"`
			Network           string `json:"network"`
			Asset             string `json:"asset"`
			Extra             struct {
				Name                string `json:"name"`
				Version             string `json:"version"`
				AssetTransferMethod string `json:"assetTransferMethod"`
			} `json:"extra"`
		} `json:"accepts"`
	}
	if err := json.Unmarshal(respBody, &pricing); err != nil || len(pricing.Accepts) == 0 {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "InvalidPricing", "402 body missing accepts")
		return fmt.Errorf("invalid 402 response")
	}

	accept := pricing.Accepts[0]
	price := accept.Amount
	if price == "" {
		price = accept.MaxAmountRequired
	}
	if price != pr.Spec.Payment.Price {
		setPurchaseCondition(&status.Conditions, "Probed", "False", "PricingMismatch",
			fmt.Sprintf("spec.price=%s but endpoint wants %s", pr.Spec.Payment.Price, price))
		return fmt.Errorf("pricing mismatch")
	}

	status.ProbedAt = time.Now().UTC().Format(time.RFC3339)
	status.ProbedPrice = price
	pr.Spec.Payment.Asset = accept.Asset
	pr.Spec.Payment.AssetTransferMethod = accept.Extra.AssetTransferMethod
	pr.Spec.Payment.EIP712Name = accept.Extra.Name
	pr.Spec.Payment.EIP712Version = accept.Extra.Version
	setPurchaseCondition(&status.Conditions, "Probed", "True", "Validated",
		fmt.Sprintf("402: %s on %s", price, accept.Network))
	return nil
}

// ── Stage 2: Load pre-signed auths from spec ────────────────────────────────
//
// buy.py signs the auths locally (it has remote-signer access in the same
// namespace) and embeds them in spec.preSignedAuths. The controller reads
// them directly from the CR — no cross-namespace Secret read needed.

func (c *Controller) reconcilePurchaseLoadAuths(ctx context.Context, status *monetizeapi.PurchaseRequestStatus, pr *monetizeapi.PurchaseRequest) error {
	auths, err := preSignedAuthMaps(pr)
	if err != nil {
		setPurchaseCondition(&status.Conditions, "AuthsLoaded", "False", "NoAuths",
			"spec.preSignedAuths is empty — buy.py should embed auths in the CR")
		return err
	}

	if signer := purchaseSignerAddress(pr.Spec.PreSignedAuths[0]); signer != "" {
		status.SignerAddress = signer
	}

	c.pendingAuths.Store(pr.Namespace+"/"+pr.Name, auths)
	status.TotalSigned = len(auths)
	setPurchaseCondition(&status.Conditions, "AuthsLoaded", "True", "Loaded",
		fmt.Sprintf("Loaded %d pre-signed auths from spec", len(auths)))
	return nil
}

// ── Stage 3: Configure sidecar ──────────────────────────────────────────────

func (c *Controller) reconcilePurchaseConfigure(ctx context.Context, status *monetizeapi.PurchaseRequestStatus, pr *monetizeapi.PurchaseRequest) error {
	if other := c.findOtherActivePurchaseForModel(pr.Namespace, pr.Name, pr.Spec.Model); other != nil {
		setPurchaseCondition(&status.Conditions, "Configured", "False", "DuplicateModel",
			fmt.Sprintf("model %s is already owned by %s/%s", pr.Spec.Model, other.Namespace, other.Name))
		return nil
	}

	key := pr.Namespace + "/" + pr.Name
	authsRaw, ok := c.pendingAuths.Load(key)
	var auths []map[string]any
	var err error
	if ok {
		auths = authsRaw.([]map[string]any)
		c.pendingAuths.Delete(key)
	} else {
		// Rebuild from spec so crash-restart does not wedge the request.
		auths, err = preSignedAuthMaps(pr)
		if err != nil {
			setPurchaseCondition(&status.Conditions, "Configured", "False", "NoAuths", "No auths available to write")
			return err
		}
	}

	buyerNS := pr.EffectiveBuyerNamespace()

	upstream := map[string]any{
		"url":                 normalizePurchasedUpstreamURL(pr.Spec.Endpoint),
		"network":             pr.Spec.Payment.Network,
		"payTo":               pr.Spec.Payment.PayTo,
		"price":               pr.Spec.Payment.Price,
		"asset":               pr.Spec.Payment.Asset,
		"assetSymbol":         pr.Spec.Payment.AssetSymbol,
		"assetDecimals":       pr.Spec.Payment.AssetDecimals,
		"assetTransferMethod": pr.Spec.Payment.AssetTransferMethod,
		"eip712Name":          pr.Spec.Payment.EIP712Name,
		"eip712Version":       pr.Spec.Payment.EIP712Version,
		"remoteModel":         pr.Spec.Model,
	}
	// Leave facilitatorURL unset so the buyer sidecar uses its built-in
	// default, matching main-branch behavior. Proper seller-specific facilitator
	// propagation should be implemented as a separate follow-up.

	if err := c.mergeBuyerConfig(ctx, buyerNS, pr.Name, upstream); err != nil {
		setPurchaseCondition(&status.Conditions, "Configured", "False", "ConfigWriteError", err.Error())
		return err
	}

	if err := c.mergeBuyerAuths(ctx, buyerNS, pr.Name, auths); err != nil {
		setPurchaseCondition(&status.Conditions, "Configured", "False", "AuthsWriteError", err.Error())
		return err
	}

	// Trigger immediate sidecar reload so it picks up the new config/auths
	// without waiting for the 5-second ticker.
	c.triggerBuyerReload(ctx, buyerNS)

	// Hot-add via /model/new API — no pod restart needed.
	paidModel := "paid/" + pr.Spec.Model
	c.addLiteLLMModelEntry(ctx, buyerNS, paidModel)

	status.Remaining = len(auths)
	status.PublicModel = paidModel
	setPurchaseCondition(&status.Conditions, "Configured", "True", "Written",
		fmt.Sprintf("Wrote %d auths to %s/x402-buyer-auths", len(auths), buyerNS))
	return nil
}

// ── Stage 4: Ready ──────────────────────────────────────────────────────────

func (c *Controller) reconcilePurchaseReady(ctx context.Context, status *monetizeapi.PurchaseRequestStatus, pr *monetizeapi.PurchaseRequest) {
	buyerNS := pr.EffectiveBuyerNamespace()
	// A purchase that was Ready and then lost its buyer status keeps the
	// "already synced" treatment: when the buyer answers again, spent auths
	// mean remaining is legitimately below the pre-signed count.
	syncedBefore := purchaseConditionIsTrue(status.Conditions, "Ready") ||
		purchaseConditionReason(status.Conditions, "Ready") == purchaseReasonBuyerUnavailable

	remaining, spent, err := c.checkBuyerStatus(ctx, buyerNS, pr.Name)
	if err != nil {
		if syncedBefore {
			setPurchaseCondition(&status.Conditions, "Ready", "False", purchaseReasonBuyerUnavailable,
				fmt.Sprintf("x402-buyer status check failed: %v", err))
		} else {
			setPurchaseCondition(&status.Conditions, "Ready", "False", "SidecarNotReady", err.Error())
		}
		return
	}

	status.Remaining = remaining
	status.Spent = spent
	expectedRemaining := len(pr.Spec.PreSignedAuths)
	if !syncedBefore && remaining != expectedRemaining {
		setPurchaseCondition(&status.Conditions, "Ready", "False", "RuntimeSyncing",
			fmt.Sprintf("Sidecar: %d remaining, %d spent (waiting for %d active auths)", remaining, spent, expectedRemaining))
		return
	}
	setPurchaseCondition(&status.Conditions, "Ready", "True", "Reconciled",
		fmt.Sprintf("Sidecar: %d remaining, %d spent", remaining, spent))
}

// ── Status helpers ──────────────────────────────────────────────────────────

func (c *Controller) updatePurchaseStatus(ctx context.Context, raw *unstructured.Unstructured, status *monetizeapi.PurchaseRequestStatus) error {
	patched := raw.DeepCopy()
	statusObj, err := runtime.DefaultUnstructuredConverter.ToUnstructured(status)
	if err != nil {
		return err
	}
	if existing, found := patched.Object["status"]; found && equality.Semantic.DeepEqual(existing, statusObj) {
		return nil
	}
	patched.Object["status"] = statusObj
	_, err = c.dynClient.Resource(monetizeapi.PurchaseRequestGVR).
		Namespace(patched.GetNamespace()).
		UpdateStatus(ctx, patched, metav1.UpdateOptions{})
	return err
}

// purchaseReasonBuyerUnavailable marks a purchase that was Ready but whose
// x402-buyer status can no longer be read.
const purchaseReasonBuyerUnavailable = "BuyerUnavailable"

func purchaseConditionReason(conditions []monetizeapi.Condition, condType string) string {
	for _, c := range conditions {
		if c.Type == condType {
			return c.Reason
		}
	}
	return ""
}

func purchaseConditionIsTrue(conditions []monetizeapi.Condition, condType string) bool {
	for _, c := range conditions {
		if c.Type == condType {
			return c.Status == "True"
		}
	}
	return false
}

func setPurchaseCondition(conditions *[]monetizeapi.Condition, condType, status, reason, message string) {
	now := metav1.Now()
	for i, c := range *conditions {
		if c.Type == condType {
			if c.Status != status {
				(*conditions)[i].LastTransitionTime = now
			}
			(*conditions)[i].Status = status
			(*conditions)[i].Reason = reason
			(*conditions)[i].Message = message
			return
		}
	}
	*conditions = append(*conditions, monetizeapi.Condition{
		Type:               condType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}
