package model

import (
	"slices"

	"gopkg.in/yaml.v3"
)

// LiteLLM Prometheus metrics (docs/observability.md "LLM performance").
//
// The settings below turn on LiteLLM's built-in `prometheus` callback, serve
// /metrics without the master key (Prometheus scrapes it in-cluster; LiteLLM
// stays ClusterIP-only) and keep label cardinality bounded.
//
// prometheus_metrics_config does two things: only the listed metrics are
// registered (every other LiteLLM metric becomes a no-op), and include_labels
// trims each metric's label set. LiteLLM rejects the whole config (the
// callback fails to start) if include_labels names a label the metric does not
// define, so every group below uses labels that exist on that metric in both
// the pinned image (Obol fork of upstream v1.105) and v1.112. Per-key /
// per-user labels (hashed_api_key, team, team_alias, end_user, user,
// user_email, client_ip, user_agent) are dropped everywhere. api_key_alias is
// kept on the token and request groups: it is the caller's litellm-clients
// alias (one value per agent, plus none for the master key), so cardinality
// stays bounded by the number of agents.
//
// The TTFT / latency / token metrics carry no api_base label; dashboards join
// them to litellm_deployment_state on model_id to get the upstream.

const prometheusCallback = "prometheus"

// liteLLMLatencyBuckets replaces LiteLLM's default latency buckets
// (…0.5, 1, 2, 5, 10, 30…) with finer ones in the 0.1–10s range where TTFT
// and short completions live, so p50/p95 interpolation is meaningful.
var liteLLMLatencyBuckets = []float64{
	0.05, 0.1, 0.2, 0.3, 0.5, 0.75, 1, 1.5, 2, 3, 4, 5, 7.5, 10,
	15, 20, 30, 45, 60, 90, 120, 180, 300, 600,
}

type liteLLMMetricGroup struct {
	group   string
	metrics []string
	labels  []string // nil: keep LiteLLM's default labels
	// perCaller appends api_key_alias to labels. Groups that gained it
	// after release are migrated on existing stacks (see
	// EnsureLiteLLMObservability).
	perCaller bool
}

const callerLabel = "api_key_alias"

var liteLLMMetricGroups = []liteLLMMetricGroup{
	{
		group: "obol-latency",
		metrics: []string{
			"litellm_llm_api_time_to_first_token_metric",
			"litellm_llm_api_latency_metric",
			"litellm_request_total_latency_metric",
		},
		labels: []string{"model", "requested_model", "model_id"},
	},
	{
		group:     "obol-tokens",
		perCaller: true,
		metrics: []string{
			"litellm_input_tokens_metric",
			"litellm_output_tokens_metric",
		},
		labels: []string{"model", "requested_model", "model_id"},
	},
	{
		group:     "obol-deployment-requests",
		perCaller: true,
		metrics: []string{
			"litellm_deployment_total_requests",
			"litellm_deployment_success_responses",
		},
		labels: []string{"requested_model", "litellm_model_name", "model_id", "api_base", "api_provider"},
	},
	{
		group:   "obol-deployment-failures",
		metrics: []string{"litellm_deployment_failure_responses"},
		labels:  []string{"requested_model", "litellm_model_name", "model_id", "api_base", "api_provider", "exception_status", "exception_class"},
	},
	{
		// model_id → api_base / api_provider lookup table for the joins.
		// Its default labels are exactly these four.
		group:   "obol-deployment-state",
		metrics: []string{"litellm_deployment_state"},
	},
	{
		group:   "obol-llm-failures",
		metrics: []string{"litellm_llm_api_failed_requests_metric"},
		labels:  []string{"model", "model_id"},
	},
	{
		group:   "obol-proxy-failures",
		metrics: []string{"litellm_proxy_failed_requests_metric"},
		labels:  []string{"requested_model", "exception_status", "exception_class", "route"},
	},
}

// LiteLLMObservabilitySettings returns the litellm_settings keys the stack
// sets for Prometheus. Each call returns fresh values.
func LiteLLMObservabilitySettings() map[string]any {
	groups := liteLLMMetricsConfig(true)

	buckets := make([]any, len(liteLLMLatencyBuckets))
	for i, b := range liteLLMLatencyBuckets {
		buckets[i] = b
	}

	return map[string]any{
		"callbacks":                         []any{prometheusCallback},
		"require_auth_for_metrics_endpoint": false,
		"prometheus_latency_buckets":        buckets,
		"prometheus_metrics_config":         groups,
	}
}

// liteLLMMetricsConfig renders prometheus_metrics_config; withCaller=false
// is the default shipped before per-caller keys (v0.19).
func liteLLMMetricsConfig(withCaller bool) []any {
	groups := make([]any, 0, len(liteLLMMetricGroups))
	for _, g := range liteLLMMetricGroups {
		entry := map[string]any{"group": g.group, "metrics": toAnySlice(g.metrics)}
		if g.labels != nil {
			labels := slices.Clone(g.labels)
			if withCaller && g.perCaller {
				labels = append(labels, callerLabel)
			}
			entry["include_labels"] = toAnySlice(labels)
		}

		groups = append(groups, entry)
	}

	return groups
}

// sameYAML reports whether a and b serialise to the same YAML, so a value
// parsed from a ConfigMap compares equal to one built in Go.
func sameYAML(a, b any) bool {
	ra, errA := yaml.Marshal(a)
	rb, errB := yaml.Marshal(b)

	return errA == nil && errB == nil && string(ra) == string(rb)
}

// EnsureLiteLLMObservability adds the Prometheus settings to cfg's
// litellm_settings without overriding anything the operator set: the
// prometheus callback is appended to an existing callbacks list, and the
// other keys are only filled in when absent. A prometheus_metrics_config
// still equal to the previous stack default is replaced by the current one
// (an operator-edited one is left alone). Returns true if cfg changed.
//
// Existing stacks keep their live litellm-config ConfigMap across upgrades
// (llm.yaml renders it via lookup), so this is what turns metrics on for
// them: `obol stack up` (restoreLiteLLMConfig) and every CLI model write
// call it.
func EnsureLiteLLMObservability(cfg *LiteLLMConfig) bool {
	if cfg.LiteLLMSettings == nil {
		cfg.LiteLLMSettings = map[string]any{}
	}

	s := cfg.LiteLLMSettings
	changed := false

	if !hasPrometheusCallback(s["callbacks"]) && !hasPrometheusCallback(s["success_callback"]) {
		switch v := s["callbacks"].(type) {
		case nil:
			s["callbacks"] = []any{prometheusCallback}
		case []any:
			s["callbacks"] = append(v, prometheusCallback)
		case string:
			s["callbacks"] = []any{v, prometheusCallback}
		default:
			// Unknown shape (e.g. a custom-callback object): leave it alone
			// rather than corrupt the operator's config.
			return changed
		}

		changed = true
	}

	if sameYAML(s["prometheus_metrics_config"], liteLLMMetricsConfig(false)) {
		s["prometheus_metrics_config"] = liteLLMMetricsConfig(true)
		changed = true
	}

	for key, value := range LiteLLMObservabilitySettings() {
		if key == "callbacks" {
			continue
		}

		if _, ok := s[key]; !ok {
			s[key] = value
			changed = true
		}
	}

	return changed
}

func hasPrometheusCallback(v any) bool {
	switch cb := v.(type) {
	case string:
		return cb == prometheusCallback
	case []any:
		return slices.ContainsFunc(cb, func(e any) bool { return e == prometheusCallback })
	case []string:
		return slices.Contains(cb, prometheusCallback)
	}

	return false
}

func toAnySlice(in []string) []any {
	out := make([]any, len(in))
	for i, s := range in {
		out[i] = s
	}

	return out
}

// LiteLLM per-caller keys (base/files/obol_auth.py, CLAUDE.md "LiteLLM
// gateway"): general_settings.custom_auth loads the hook the litellm pod's
// init container copies next to config.yaml.

// LiteLLMAuthSettings returns the general_settings keys that turn on the
// per-caller key hook. Each call returns fresh values.
func LiteLLMAuthSettings() map[string]any {
	return map[string]any{
		"custom_auth":                   "obol_auth.user_api_key_auth",
		"custom_auth_run_common_checks": true,
	}
}

// EnsureLiteLLMAuth sets the per-caller key settings in cfg's
// general_settings, overriding other values: agents get tokens the hook must
// check. Returns true if cfg changed.
//
// Only call it after the base chart sync (`obol stack up`, `obol upgrade`)
// and only when LiteLLMAuthHookDeployed: a LiteLLM pod from an older chart has
// no obol_auth.py and would not start with custom_auth set. Other writers
// keep the keys because they preserve general_settings.
func EnsureLiteLLMAuth(cfg *LiteLLMConfig) bool {
	if cfg.GeneralSettings == nil {
		cfg.GeneralSettings = map[string]any{}
	}

	changed := false
	for key, value := range LiteLLMAuthSettings() {
		if cfg.GeneralSettings[key] != value {
			cfg.GeneralSettings[key] = value
			changed = true
		}
	}

	return changed
}
