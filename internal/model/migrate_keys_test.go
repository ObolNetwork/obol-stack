package model

import "testing"

func TestMigratePlaintextEntries(t *testing.T) {
	entries := []ModelEntry{
		{ModelName: "my-vllm", LiteLLMParams: LiteLLMParams{Model: "openai/my-vllm", APIKey: "sk-secret"}},
		{ModelName: "keyless", LiteLLMParams: LiteLLMParams{Model: "openai/keyless", APIKey: "none"}},
		{ModelName: "claude", LiteLLMParams: LiteLLMParams{Model: "anthropic/claude", APIKey: "os.environ/ANTHROPIC_API_KEY"}},
		{ModelName: "ollama", LiteLLMParams: LiteLLMParams{Model: "ollama/qwen"}},
		{ModelName: "paid/*", LiteLLMParams: LiteLLMParams{Model: "openai/*", APIKey: "unused"}},
		{ModelName: "paid/qwen", LiteLLMParams: LiteLLMParams{Model: "openai/qwen", APIKey: "anything"}},
	}
	moved := migratePlaintextEntries(entries)
	if len(moved) != 1 || moved["CUSTOM_MY_VLLM_API_KEY"] != "sk-secret" {
		t.Fatalf("moved = %v, want only CUSTOM_MY_VLLM_API_KEY", moved)
	}
	if got := entries[0].LiteLLMParams.APIKey; got != "os.environ/CUSTOM_MY_VLLM_API_KEY" {
		t.Fatalf("migrated api_key = %q", got)
	}
	if got := entries[5].LiteLLMParams.APIKey; got != "anything" {
		t.Fatalf("paid/* route rewritten to %q; it belongs to the controller", got)
	}
	if again := migratePlaintextEntries(entries); len(again) != 0 {
		t.Fatalf("second pass moved %v; want idempotent", again)
	}
}
