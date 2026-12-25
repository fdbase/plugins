package main

import (
	"strings"
	"testing"
)

func mustParseDoc(t *testing.T, md string) *DocDocument {
	t.Helper()
	d, err := ParseFdbDocMarkdown(md)
	if err != nil {
		t.Fatalf("ParseFdbDocMarkdown failed: %v", err)
	}
	return d
}

func TestThreeWayMerge_ConflictFreeDistinctBlocks(t *testing.T) {
	baseMD := `---
fdb_schema: fdb.docir/v2
doc_id: doc_merge_1
title: Spec Draft
---

# Spec Draft <!-- #blk_h1 -->

First paragraph original. <!-- #blk_p1 -->

Second paragraph original. <!-- #blk_p2 -->
`
	base := mustParseDoc(t, baseMD)

	// User A edits blk_p1 and adds blk_p3 after blk_p2
	ours, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{
			{Op: "replace_block", BlockID: "blk_p1", Markdown: "First paragraph edited by Alice."},
			{Op: "insert_after", AfterID: "blk_p2", BlockID: "blk_p3_alice", Markdown: "Alice appended block."},
		},
	})
	if err != nil {
		t.Fatalf("patch ours: %v", err)
	}

	// User B concurrently edits blk_p2 and adds blk_p4 after blk_p2 (same position -> SortKey collision test!)
	theirs, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{
			{Op: "replace_block", BlockID: "blk_p2", Markdown: "Second paragraph edited by Bob."},
			{Op: "insert_after", AfterID: "blk_p2", BlockID: "blk_p4_bob", Markdown: "Bob appended block."},
		},
	})
	if err != nil {
		t.Fatalf("patch theirs: %v", err)
	}

	res, err := ThreeWayMerge(base, ours, theirs)
	if err != nil {
		t.Fatalf("ThreeWayMerge failed: %v", err)
	}
	if res.HasConflicts || len(res.Conflicts) != 0 {
		t.Fatalf("expected 0 conflicts, got %+v", res.Conflicts)
	}
	if got := plainTextOfInlines(res.Merged.Blocks["blk_p1"].Inlines); got != "First paragraph edited by Alice." {
		t.Fatalf("expected Alice's edit on blk_p1, got %q", got)
	}
	if got := plainTextOfInlines(res.Merged.Blocks["blk_p2"].Inlines); got != "Second paragraph edited by Bob." {
		t.Fatalf("expected Bob's edit on blk_p2, got %q", got)
	}
	if _, ok := res.Merged.Blocks["blk_p3_alice"]; !ok {
		t.Fatalf("missing Alice's inserted block")
	}
	if _, ok := res.Merged.Blocks["blk_p4_bob"]; !ok {
		t.Fatalf("missing Bob's inserted block")
	}

	// Verify sibling sort keys are strictly unique and valid after collision separation
	top := res.Merged.ChildrenOf(RootBlockID)
	seenKeys := make(map[string]bool)
	for i, blk := range top {
		if err := ValidateFracKey(blk.SortKey); err != nil {
			t.Fatalf("invalid sort_key %q on %s: %v", blk.SortKey, blk.ID, err)
		}
		if seenKeys[blk.SortKey] {
			t.Fatalf("duplicate sort_key %q after merge", blk.SortKey)
		}
		seenKeys[blk.SortKey] = true
		if i > 0 && !(top[i-1].SortKey < blk.SortKey) {
			t.Fatalf("sort order broken: %q >= %q", top[i-1].SortKey, blk.SortKey)
		}
	}
}

func TestThreeWayMerge_OrthogonalContentAndMove(t *testing.T) {
	base := mustParseDoc(t, "# Title <!-- #blk_h1 -->\n\nAlpha <!-- #blk_a -->\n\nBeta <!-- #blk_b -->\n")

	// Alice edits blk_a text
	ours, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{{Op: "replace_block", BlockID: "blk_a", Markdown: "Alpha Updated"}},
	})
	if err != nil {
		t.Fatalf("patch ours: %v", err)
	}

	// Bob moves blk_a after blk_b without changing text
	theirs, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{{Op: "move_block", BlockID: "blk_a", AfterID: "blk_b"}},
	})
	if err != nil {
		t.Fatalf("patch theirs: %v", err)
	}

	res, err := ThreeWayMerge(base, ours, theirs)
	if err != nil {
		t.Fatalf("ThreeWayMerge failed: %v", err)
	}
	if res.HasConflicts {
		t.Fatalf("expected orthogonal content+move merge without conflicts, got %+v", res.Conflicts)
	}
	if got := plainTextOfInlines(res.Merged.Blocks["blk_a"].Inlines); got != "Alpha Updated" {
		t.Fatalf("expected Alice's content, got %q", got)
	}
	top := res.Merged.ChildrenOf(RootBlockID)
	if top[len(top)-1].ID != "blk_a" {
		t.Fatalf("expected blk_a moved to end, got order %v", []string{top[0].ID, top[1].ID, top[2].ID})
	}
}

func TestThreeWayMerge_SameBlockConflictsAndResolution(t *testing.T) {
	base := mustParseDoc(t, "# Doc <!-- #blk_h1 -->\n\nShared paragraph. <!-- #blk_shared -->\n\nTo delete. <!-- #blk_del -->\n")

	// Alice modifies blk_shared and deletes blk_del
	ours, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{
			{Op: "replace_block", BlockID: "blk_shared", Markdown: "Alice version of shared."},
			{Op: "delete_block", BlockID: "blk_del"},
		},
	})
	if err != nil {
		t.Fatalf("patch ours: %v", err)
	}

	// Bob modifies both blk_shared and blk_del concurrently
	theirs, err := ApplyBlockPatches(base, PatchBlocksRequest{
		Ops: []BlockPatchOp{
			{Op: "replace_block", BlockID: "blk_shared", Markdown: "Bob version of shared."},
			{Op: "replace_block", BlockID: "blk_del", Markdown: "Bob kept and edited del."},
		},
	})
	if err != nil {
		t.Fatalf("patch theirs: %v", err)
	}

	res, err := ThreeWayMerge(base, ours, theirs)
	if err != nil {
		t.Fatalf("ThreeWayMerge failed: %v", err)
	}
	if !res.HasConflicts || len(res.Conflicts) != 2 {
		t.Fatalf("expected 2 conflicts, got %d (%+v)", len(res.Conflicts), res.Conflicts)
	}

	byID := make(map[string]BlockConflict)
	for _, c := range res.Conflicts {
		byID[c.BlockID] = c
	}
	if byID["blk_shared"].Kind != ConflictEditEdit {
		t.Fatalf("expected edit_edit conflict on blk_shared, got %+v", byID["blk_shared"])
	}
	if byID["blk_del"].Kind != ConflictDeleteEdit {
		t.Fatalf("expected delete_edit conflict on blk_del, got %+v", byID["blk_del"])
	}

	// Resolve: take theirs for blk_shared, delete blk_del
	resolved, err := ResolveConflicts(res.Merged, res.Conflicts, []ConflictResolution{
		{BlockID: "blk_shared", Choice: "theirs"},
		{BlockID: "blk_del", Choice: "delete"},
	})
	if err != nil {
		t.Fatalf("ResolveConflicts failed: %v", err)
	}
	if got := plainTextOfInlines(resolved.Blocks["blk_shared"].Inlines); got != "Bob version of shared." {
		t.Fatalf("expected Bob's version after resolution, got %q", got)
	}
	if _, exists := resolved.Blocks["blk_del"]; exists {
		t.Fatalf("expected blk_del removed after delete resolution")
	}

	// Negative resolution check
	if _, err := ResolveConflicts(res.Merged, res.Conflicts, []ConflictResolution{
		{BlockID: "blk_shared", Choice: "invalid_choice"},
	}); err == nil || !strings.Contains(err.Error(), "unsupported choice") {
		t.Fatalf("expected unsupported choice error, got %v", err)
	}
}
