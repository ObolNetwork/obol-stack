package stack

import (
	"slices"
	"strings"
	"testing"
)

func TestOtherObolClusters(t *testing.T) {
	// docker ps prints one label per container, so a cluster repeats.
	labels := strings.Join([]string{
		"obol-stack-content-ray", "obol-stack-content-ray", // server + serverlb
		"obol-stack-polished-hawk", "something-else", "obol-stack-polished-hawk",
	}, "\n")
	got := otherObolClusters(labels, "polished-hawk")
	if !slices.Equal(got, []string{"obol-stack-content-ray"}) {
		t.Fatalf("others = %v, want [obol-stack-content-ray]", got)
	}
	if got := otherObolClusters("obol-stack-polished-hawk\n", "polished-hawk"); len(got) != 0 {
		t.Fatalf("only this stack left: others = %v, want none", got)
	}
	if got := otherObolClusters("", "x"); len(got) != 0 {
		t.Fatalf("no clusters: others = %v", got)
	}
}

// A stopped cluster keeps its containers (docker ps -a), so its network must
// not be reclaimed: `stack up` would fail with "network ... not found".
func TestExistingK3dClusters_KeepsStoppedClustersNetwork(t *testing.T) {
	// One label line per container: a stopped cluster's server + serverlb.
	existing := existingK3dClusters(strings.Join([]string{
		"obol-stack-holy-gopher", "obol-stack-holy-gopher", // server + serverlb
		"obol-stack-content-ray",
	}, "\n"))
	for _, network := range []string{"k3d-obol-stack-holy-gopher", "k3d-obol-stack-content-ray"} {
		if !existing[strings.TrimPrefix(network, "k3d-")] {
			t.Errorf("%s would be reclaimed although its cluster still exists", network)
		}
	}
	if existing["obol-stack-dear-kitten"] {
		t.Error("a purged cluster counted as existing")
	}
}
