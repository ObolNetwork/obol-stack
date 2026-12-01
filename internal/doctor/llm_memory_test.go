package doctor

import (
	"context"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/model"
)

func TestCheckLLMMemoryFit(t *testing.T) {
	origList, origGPU, origGOOS := ollamaListModelsFn, ollamaDiscreteGPUFn, ollamaGOOS
	origRAM, origUsage := hostRAMDarwinFn, containerMemUsageFn
	t.Cleanup(func() {
		ollamaListModelsFn, ollamaDiscreteGPUFn, ollamaGOOS = origList, origGPU, origGOOS
		hostRAMDarwinFn, containerMemUsageFn = origRAM, origUsage
	})

	ollamaDiscreteGPUFn = func(context.Context, *Env) bool { return false }
	ollamaListModelsFn = func() ([]model.OllamaModel, error) {
		return []model.OllamaModel{
			{Name: "gemma4:26b", Size: 17 * gib},
			{Name: "qwen3.5:9b", Size: 6 * gib},
			{Name: "gpt-oss:120b-cloud", Size: 400},
		}, nil
	}
	usage := int64(6 * gib)
	containerMemUsageFn = func(context.Context, *Env, string) (int64, bool) { return usage, true }

	env := func(t *testing.T, memTotal, k3dCap string, extra map[string]string) *Env {
		t.Helper()
		cmds := map[string]string{
			"docker info":    `{"ServerVersion":"27.0","OperatingSystem":"Linux","MemTotal":` + memTotal + `,"NCPU":16}`,
			"docker inspect": k3dCap + "\n",
		}
		maps.Copy(cmds, extra)
		e := fakeEnv(t, cmds)
		if err := os.WriteFile(filepath.Join(e.Cfg.ConfigDir, ".stack-id"), []byte("happy-fox\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return e
	}
	const (
		gib32 = "34359738368"
		gib64 = "68719476736"
		gib24 = "25769803776"
		gib40 = "42949672960"
	)

	t.Run("linux: suggests a lower cap the cluster can live with", func(t *testing.T) {
		ollamaGOOS = "linux"
		usage = 6 * gib
		r := checkLLMMemoryFit(context.Background(), env(t, gib32, gib24, nil))
		// largest pulled 17 GiB + 6 GiB reserve = 23 > 8 left; 32-23 = 9 GiB >= 7 GiB floor
		if r.Status != StatusWarn || !strings.Contains(r.Message, "largest pulled model gemma4:26b") || !strings.Contains(r.Fix, "docker update --memory 9g") {
			t.Fatalf("got %+v, want warn suggesting a 9g cap", r)
		}
	})

	t.Run("linux: never suggests a cap below current usage", func(t *testing.T) {
		ollamaGOOS = "linux"
		usage = 15 * gib
		r := checkLLMMemoryFit(context.Background(), env(t, gib32, gib24, nil))
		if r.Status != StatusWarn || strings.Contains(r.Fix, "docker update") || !strings.Contains(r.Fix, "smaller local model") {
			t.Fatalf("got %+v, want warn without a docker update suggestion", r)
		}
	})

	t.Run("linux: ok with room to spare", func(t *testing.T) {
		ollamaGOOS = "linux"
		r := checkLLMMemoryFit(context.Background(), env(t, gib64, gib40, nil))
		if r.Status != StatusOK {
			t.Fatalf("got %+v, want OK", r)
		}
	})

	t.Run("sizes the model LiteLLM uses, not the largest pulled", func(t *testing.T) {
		ollamaGOOS = "linux"
		usage = 6 * gib
		e := env(t, gib32, gib24, map[string]string{
			"kubectl": "model_list:\n- model_name: claude\n  litellm_params:\n    model: anthropic/claude\n- model_name: qwen3.5:9b\n  litellm_params:\n    model: ollama_chat/qwen3.5:9b\n- model_name: gemma4:26b\n  litellm_params:\n    model: ollama_chat/gemma4:26b\n",
		})
		e.clusterUp = true
		r := checkLLMMemoryFit(context.Background(), e)
		// 6 + 6 = 12 > 8 left above a 24 GiB cap; 32-12 = 20 GiB suggested
		if r.Status != StatusWarn || !strings.Contains(r.Message, "first local model qwen3.5:9b") || !strings.Contains(r.Fix, "--memory 20g") {
			t.Fatalf("got %+v, want warn about qwen3.5:9b with a 20g cap", r)
		}
	})

	t.Run("darwin: points at Docker Desktop, not the k3d cap", func(t *testing.T) {
		ollamaGOOS = "darwin"
		hostRAMDarwinFn = func(context.Context, *Env) (int64, error) { return 48 * gib, nil }
		r := checkLLMMemoryFit(context.Background(), env(t, gib32, gib24, nil))
		// 48 GiB Mac, 32 GiB VM: 16 left < 23 needed; limit 48-23 = 25 GiB
		if r.Status != StatusWarn || !strings.Contains(r.Fix, "Docker Desktop's memory limit to 25 GiB") || strings.Contains(r.Fix, "docker update") {
			t.Fatalf("got %+v, want a Docker Desktop limit fix", r)
		}
	})

	t.Run("darwin: ok when the VM leaves enough", func(t *testing.T) {
		ollamaGOOS = "darwin"
		hostRAMDarwinFn = func(context.Context, *Env) (int64, error) { return 64 * gib, nil }
		r := checkLLMMemoryFit(context.Background(), env(t, gib32, gib24, nil))
		if r.Status != StatusOK {
			t.Fatalf("got %+v, want OK", r)
		}
	})
}

func TestParseDockerBytes(t *testing.T) {
	for in, want := range map[string]int64{"5GiB": 5 * gib, "512MiB": 512 << 20, "1.5GB": 1_500_000_000, "0B": 0} {
		if got, ok := parseDockerBytes(in); !ok || got != want {
			t.Errorf("parseDockerBytes(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	if _, ok := parseDockerBytes("lots"); ok {
		t.Error("parseDockerBytes(lots) ok, want failure")
	}
}
