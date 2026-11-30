package network

import (
	"fmt"
	"testing"

	"github.com/ObolNetwork/obol-stack/internal/embed"
)

// TestEthereumHelmfile_LighthouseHoodiPin keeps the Lighthouse release
// candidate that schedules Hoodi's Gloas fork on Hoodi only: every other
// network stays on the renovate-tracked stable pin.
func TestEthereumHelmfile_LighthouseHoodiPin(t *testing.T) {
	for net, want := range map[string]string{
		"hoodi":   "v8.4.0-rc.1",
		"sepolia": "v8.3.3",
		"mainnet": "v8.3.3",
	} {
		t.Run(net, func(t *testing.T) {
			state := renderEthereumHelmfile(t, map[string]any{
				"id": net + "-node", "network": net, "executionClient": "reth", "consensusClient": "lighthouse", "mode": "full",
			})
			lh := clientValues(t, state, "lighthouse")
			image, ok := lh["image"].(map[string]any)
			if !ok {
				t.Fatalf("lighthouse has no image block: %v", lh)
			}
			if got := fmt.Sprint(image["tag"]); got != want {
				t.Fatalf("lighthouse tag on %s = %q, want %q", net, got, want)
			}
		})
	}
}

// TestPinnedImageTagsMatchRender keeps the sync guard's text parse of the
// pins in step with what the template renders, for every client on every
// network, so a per-network pin (like Lighthouse's on Hoodi) is read right.
func TestPinnedImageTagsMatchRender(t *testing.T) {
	helmfile, err := embed.ReadEmbeddedNetworkFile("ethereum", "helmfile.yaml.gotmpl")
	if err != nil {
		t.Fatal(err)
	}
	pairs := []struct{ el, cl string }{
		{"reth", "lighthouse"},
		{"geth", "prysm"},
		{"nethermind", "teku"},
		{"besu", "nimbus"},
		{"erigon", "lodestar"},
		{"reth", "grandine"},
		{"reth", "silver"},
	}
	for _, net := range []string{"hoodi", "sepolia", "mainnet"} {
		pins := pinnedImageTags(helmfile, net)
		for _, p := range pairs {
			state := renderEthereumHelmfile(t, map[string]any{
				"id": net + "-node", "network": net, "executionClient": p.el, "consensusClient": p.cl, "mode": "full",
			})
			for _, client := range []string{p.el, p.cl} {
				image, _ := clientValues(t, state, client)["image"].(map[string]any)
				if got, want := pins[client], fmt.Sprint(image["tag"]); got != want {
					t.Errorf("%s on %s: parsed pin %q, rendered tag %q", client, net, got, want)
				}
			}
		}
	}
}
