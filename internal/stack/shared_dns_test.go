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
