package search

import (
	"testing"
)

func TestVectorStoreSlabLifecycleAndTopK(t *testing.T) {
	t.Parallel()
	vs := NewVectorStore()

	insertIntoSlabs(vs.slabs, vs.locs, "m1", "vision", "p1", []float32{1, 0, 0, 0})
	insertIntoSlabs(vs.slabs, vs.locs, "m2", "vision", "p1", []float32{0.8, 0.6, 0, 0})
	insertIntoSlabs(vs.slabs, vs.locs, "m3", "vision", "p1", []float32{0.6, 0.8, 0, 0})
	insertIntoSlabs(vs.slabs, vs.locs, "m4", "vision", "p1", []float32{0, 1, 0, 0})
	insertIntoSlabs(vs.slabs, vs.locs, "other", "vision", "p2", []float32{1, 0, 0, 0})

	// Swap-remove m2 so m4 swaps into index 1 cleanly without corrupting locs.
	removeFromSlabs(vs.slabs, vs.locs, "m2", "vision")
	if _, exists := vs.locs[mediaSpaceKey{mediaID: "m2", space: "vision"}]; exists {
		t.Fatal("removed m2 still present in locs")
	}

	cands, hasMore := vs.topCandidates(scoreOpts{
		space:     "vision",
		profiles:  []string{"p1"},
		query:     []float32{1, 0, 0, 0},
		excludeID: "m1",
		limit:     1,
	})
	if !hasMore || len(cands) != 1 || cands[0].id != "m3" {
		t.Fatalf("topCandidates got %+v hasMore=%v, want [m3] true", cands, hasMore)
	}

	// Cursor after m3 should return m4 cleanly with hasMore=false.
	next, hasMore2 := vs.topCandidates(scoreOpts{
		space:          "vision",
		profiles:       []string{"p1"},
		query:          []float32{1, 0, 0, 0},
		excludeID:      "m1",
		hasCursor:      true,
		cursorDistance: cands[0].distance,
		cursorID:       cands[0].id,
		limit:          2,
	})
	if hasMore2 || len(next) != 1 || next[0].id != "m4" {
		t.Fatalf("cursor page got %+v hasMore=%v, want [m4] false", next, hasMore2)
	}

	// Removing remaining item deletes empty slab.
	removeFromSlabs(vs.slabs, vs.locs, "other", "vision")
	if _, exists := vs.slabs[spaceProfileKey{space: "vision", profile: "p2", dims: 4}]; exists {
		t.Fatal("empty slab not cleaned up")
	}
}
