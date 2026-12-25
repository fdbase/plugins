// merge.go implements block-level optimistic locking and three-way conflict-free auto-merge
// over FDBase ext-doc flat Block Maps (keyed by blk_id + block version).
//
// Rules:
//   - Concurrent modifications to distinct blocks merge automatically with zero conflict.
//   - Identical concurrent modifications or deletions converge cleanly without conflict.
//   - Same-block divergent edits, edit-vs-delete, or same-ID divergent inserts emit
//     structured BlockConflict entries (base / ours / theirs) for human resolution.
//   - Sibling SortKey collisions caused by concurrent inserts at the same position are
//     deterministically separated via Base62 Fractional Indexing.
//
// Copyright 2026 Ningbo Xinghe Chuangzhi Technology Co., Ltd. and FDBase Contributors.
// Licensed under the Apache License, Version 2.0.
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"
)

// ConflictKind categorizes a block-level three-way merge conflict.
type ConflictKind string

const (
	ConflictEditEdit     ConflictKind = "edit_edit"
	ConflictEditDelete   ConflictKind = "edit_delete"
	ConflictDeleteEdit   ConflictKind = "delete_edit"
	ConflictMoveConflict ConflictKind = "move_conflict"
	ConflictAddAdd       ConflictKind = "add_add"
)

// BlockConflict describes one unresolved same-block collision for human or UI review.
type BlockConflict struct {
	BlockID       string       `json:"block_id"`
	Kind          ConflictKind `json:"kind"`
	BaseVersion   int          `json:"base_version"`
	OursVersion   int          `json:"ours_version"`
	TheirsVersion int          `json:"theirs_version"`
	BaseBlock     *DocBlock    `json:"base_block,omitempty"`
	OursBlock     *DocBlock    `json:"ours_block,omitempty"`
	TheirsBlock   *DocBlock    `json:"theirs_block,omitempty"`
	Message       string       `json:"message"`
}

// MergeResult is returned by ThreeWayMerge.
type MergeResult struct {
	Merged             *DocDocument    `json:"merged"`
	AutoMergedBlockIDs []string        `json:"auto_merged_block_ids"`
	Conflicts          []BlockConflict `json:"conflicts"`
	HasConflicts       bool            `json:"has_conflicts"`
}

// ConflictResolution describes a user/agent decision for one BlockConflict.
type ConflictResolution struct {
	BlockID string    `json:"block_id"`
	Choice  string    `json:"choice"` // "ours" | "theirs" | "delete" | "custom"
	Custom  *DocBlock `json:"custom,omitempty"`
}

// ThreeWayMerge performs a deterministic block-level three-way merge of ours and theirs against base.
func ThreeWayMerge(base, ours, theirs *DocDocument) (*MergeResult, error) {
	if base == nil || ours == nil || theirs == nil {
		return nil, errors.New("merge: base, ours, and theirs documents are required")
	}

	bDoc, err := base.Clone()
	if err != nil {
		return nil, err
	}
	oDoc, err := ours.Clone()
	if err != nil {
		return nil, err
	}
	tDoc, err := theirs.Clone()
	if err != nil {
		return nil, err
	}
	bDoc.Normalize()
	oDoc.Normalize()
	tDoc.Normalize()

	rootID := firstNonEmpty(bDoc.RootID, oDoc.RootID, tDoc.RootID, RootBlockID)
	merged := &DocDocument{
		Schema:         DocIRSchemaV2,
		DocID:          firstNonEmpty(oDoc.DocID, tDoc.DocID, bDoc.DocID),
		Title:          mergeStringField(bDoc.Title, oDoc.Title, tDoc.Title),
		Language:       mergeStringField(bDoc.Language, oDoc.Language, tDoc.Language),
		Space:          mergeStringField(bDoc.Space, oDoc.Space, tDoc.Space),
		RelPath:        mergeStringField(bDoc.RelPath, oDoc.RelPath, tDoc.RelPath),
		Version:        maxInt(oDoc.Version, tDoc.Version) + 1,
		UpdatedAt:      time.Now().UTC().Format(time.RFC3339),
		RootID:         rootID,
		HasFrontmatter: bDoc.HasFrontmatter || oDoc.HasFrontmatter || tDoc.HasFrontmatter,
		Blocks:         make(map[string]*DocBlock),
	}

	idSet := make(map[string]struct{}, len(bDoc.Blocks)+len(oDoc.Blocks)+len(tDoc.Blocks))
	for id := range bDoc.Blocks {
		idSet[id] = struct{}{}
	}
	for id := range oDoc.Blocks {
		idSet[id] = struct{}{}
	}
	for id := range tDoc.Blocks {
		idSet[id] = struct{}{}
	}
	allIDs := make([]string, 0, len(idSet))
	for id := range idSet {
		allIDs = append(allIDs, id)
	}
	sort.Strings(allIDs)

	autoMerged := make([]string, 0)
	conflicts := make([]BlockConflict, 0)

	for _, id := range allIDs {
		bBlk := bDoc.Blocks[id]
		oBlk := oDoc.Blocks[id]
		tBlk := tDoc.Blocks[id]

		switch {
		case bBlk == nil && oBlk != nil && tBlk == nil:
			// Added only in ours
			cp := cloneDocBlock(oBlk)
			merged.Blocks[id] = cp
			autoMerged = append(autoMerged, id)

		case bBlk == nil && oBlk == nil && tBlk != nil:
			// Added only in theirs
			cp := cloneDocBlock(tBlk)
			merged.Blocks[id] = cp
			autoMerged = append(autoMerged, id)

		case bBlk == nil && oBlk != nil && tBlk != nil:
			// Both added the same block ID
			if blocksSemanticallyEqual(oBlk, tBlk) {
				cp := cloneDocBlock(oBlk)
				cp.Version = maxInt(oBlk.Version, tBlk.Version)
				merged.Blocks[id] = cp
				autoMerged = append(autoMerged, id)
			} else {
				merged.Blocks[id] = cloneDocBlock(oBlk)
				conflicts = append(conflicts, BlockConflict{
					BlockID:       id,
					Kind:          ConflictAddAdd,
					BaseVersion:   0,
					OursVersion:   oBlk.Version,
					TheirsVersion: tBlk.Version,
					OursBlock:     cloneDocBlock(oBlk),
					TheirsBlock:   cloneDocBlock(tBlk),
					Message:       fmt.Sprintf("block %q was independently added with different content in both versions", id),
				})
			}

		case bBlk != nil && oBlk == nil && tBlk == nil:
			// Deleted in both — clean convergence
			autoMerged = append(autoMerged, id)

		case bBlk != nil && oBlk == nil && tBlk != nil:
			// Deleted in ours
			if blocksSemanticallyEqual(bBlk, tBlk) && tBlk.Version == bBlk.Version {
				// Theirs did not change it -> safe auto-delete
				autoMerged = append(autoMerged, id)
			} else {
				// Conflict: deleted in ours, modified in theirs -> keep theirs temporarily to prevent silent loss
				merged.Blocks[id] = cloneDocBlock(tBlk)
				conflicts = append(conflicts, BlockConflict{
					BlockID:       id,
					Kind:          ConflictDeleteEdit,
					BaseVersion:   bBlk.Version,
					OursVersion:   0,
					TheirsVersion: tBlk.Version,
					BaseBlock:     cloneDocBlock(bBlk),
					TheirsBlock:   cloneDocBlock(tBlk),
					Message:       fmt.Sprintf("block %q was deleted locally but modified remotely (v%d -> v%d)", id, bBlk.Version, tBlk.Version),
				})
			}

		case bBlk != nil && oBlk != nil && tBlk == nil:
			// Deleted in theirs
			if blocksSemanticallyEqual(bBlk, oBlk) && oBlk.Version == bBlk.Version {
				// Ours did not change it -> safe auto-delete
				autoMerged = append(autoMerged, id)
			} else {
				// Conflict: modified in ours, deleted in theirs -> keep ours temporarily
				merged.Blocks[id] = cloneDocBlock(oBlk)
				conflicts = append(conflicts, BlockConflict{
					BlockID:       id,
					Kind:          ConflictEditDelete,
					BaseVersion:   bBlk.Version,
					OursVersion:   oBlk.Version,
					TheirsVersion: 0,
					BaseBlock:     cloneDocBlock(bBlk),
					OursBlock:     cloneDocBlock(oBlk),
					Message:       fmt.Sprintf("block %q was modified locally (v%d -> v%d) but deleted remotely", id, bBlk.Version, oBlk.Version),
				})
			}

		case bBlk != nil && oBlk != nil && tBlk != nil:
			oChanged := !blocksSemanticallyEqual(bBlk, oBlk)
			tChanged := !blocksSemanticallyEqual(bBlk, tBlk)
			switch {
			case !oChanged && !tChanged:
				cp := cloneDocBlock(bBlk)
				cp.Version = maxInt(oBlk.Version, tBlk.Version)
				merged.Blocks[id] = cp

			case oChanged && !tChanged:
				cp := cloneDocBlock(oBlk)
				cp.Version = maxInt(oBlk.Version, tBlk.Version) + 1
				merged.Blocks[id] = cp
				autoMerged = append(autoMerged, id)

			case !oChanged && tChanged:
				cp := cloneDocBlock(tBlk)
				cp.Version = maxInt(oBlk.Version, tBlk.Version) + 1
				merged.Blocks[id] = cp
				autoMerged = append(autoMerged, id)

			default:
				// Both changed the same block.
				if blocksSemanticallyEqual(oBlk, tBlk) {
					cp := cloneDocBlock(oBlk)
					cp.Version = maxInt(oBlk.Version, tBlk.Version) + 1
					merged.Blocks[id] = cp
					autoMerged = append(autoMerged, id)
					continue
				}
				// Check if one side only moved the block and the other only edited its content.
				oContentChanged := !blockContentEqual(bBlk, oBlk)
				tContentChanged := !blockContentEqual(bBlk, tBlk)
				oPosChanged := bBlk.ParentID != oBlk.ParentID || bBlk.SortKey != oBlk.SortKey
				tPosChanged := bBlk.ParentID != tBlk.ParentID || bBlk.SortKey != tBlk.SortKey

				if oContentChanged && !oPosChanged && !tContentChanged && tPosChanged {
					// Ours edited content, theirs moved position -> clean orthogonal merge!
					cp := cloneDocBlock(oBlk)
					cp.ParentID = tBlk.ParentID
					cp.SortKey = tBlk.SortKey
					cp.Version = maxInt(oBlk.Version, tBlk.Version) + 1
					merged.Blocks[id] = cp
					autoMerged = append(autoMerged, id)
					continue
				}
				if tContentChanged && !tPosChanged && !oContentChanged && oPosChanged {
					// Theirs edited content, ours moved position -> clean orthogonal merge!
					cp := cloneDocBlock(tBlk)
					cp.ParentID = oBlk.ParentID
					cp.SortKey = oBlk.SortKey
					cp.Version = maxInt(oBlk.Version, tBlk.Version) + 1
					merged.Blocks[id] = cp
					autoMerged = append(autoMerged, id)
					continue
				}

				kind := ConflictEditEdit
				if !oContentChanged && !tContentChanged && oPosChanged && tPosChanged {
					kind = ConflictMoveConflict
				}
				// Default preview keeps ours while reporting full structured conflict.
				merged.Blocks[id] = cloneDocBlock(oBlk)
				conflicts = append(conflicts, BlockConflict{
					BlockID:       id,
					Kind:          kind,
					BaseVersion:   bBlk.Version,
					OursVersion:   oBlk.Version,
					TheirsVersion: tBlk.Version,
					BaseBlock:     cloneDocBlock(bBlk),
					OursBlock:     cloneDocBlock(oBlk),
					TheirsBlock:   cloneDocBlock(tBlk),
					Message:       fmt.Sprintf("block %q has concurrent %s conflict (base v%d, ours v%d, theirs v%d)", id, kind, bBlk.Version, oBlk.Version, tBlk.Version),
				})
			}
		}
	}

	// Ensure tree integrity after merging:
	// 1. Re-parent any orphaned block whose parent was deleted to rootID so no edits are silently dropped.
	for _, blk := range merged.Blocks {
		if blk.ParentID != rootID {
			if _, ok := merged.Blocks[blk.ParentID]; !ok {
				blk.ParentID = rootID
			}
		}
	}
	// 2. Break any parent cycle introduced by concurrent moves.
	breakParentCycles(merged, rootID)
	// 3. Deterministically separate identical sibling SortKeys caused by concurrent inserts.
	if err := resolveSiblingSortKeyCollisions(merged); err != nil {
		return nil, err
	}

	return &MergeResult{
		Merged:             merged,
		AutoMergedBlockIDs: autoMerged,
		Conflicts:          conflicts,
		HasConflicts:       len(conflicts) > 0,
	}, nil
}

// ResolveConflicts applies explicit user/agent choices onto a MergeResult's merged document.
func ResolveConflicts(merged *DocDocument, conflicts []BlockConflict, resolutions []ConflictResolution) (*DocDocument, error) {
	if merged == nil {
		return nil, errors.New("resolve: merged document is required")
	}
	cp, err := merged.Clone()
	if err != nil {
		return nil, err
	}
	conflictByID := make(map[string]BlockConflict, len(conflicts))
	for _, c := range conflicts {
		conflictByID[c.BlockID] = c
	}

	for _, r := range resolutions {
		c, ok := conflictByID[r.BlockID]
		if !ok {
			return nil, fmt.Errorf("resolve: unknown conflict block_id %q", r.BlockID)
		}
		switch r.Choice {
		case "ours":
			if c.OursBlock == nil {
				deleteSubtreeChildren(cp, r.BlockID)
				delete(cp.Blocks, r.BlockID)
			} else {
				blk := cloneDocBlock(c.OursBlock)
				blk.Version = maxInt(c.OursVersion, c.TheirsVersion) + 1
				cp.Blocks[r.BlockID] = blk
			}
		case "theirs":
			if c.TheirsBlock == nil {
				deleteSubtreeChildren(cp, r.BlockID)
				delete(cp.Blocks, r.BlockID)
			} else {
				blk := cloneDocBlock(c.TheirsBlock)
				blk.Version = maxInt(c.OursVersion, c.TheirsVersion) + 1
				cp.Blocks[r.BlockID] = blk
			}
		case "delete":
			deleteSubtreeChildren(cp, r.BlockID)
			delete(cp.Blocks, r.BlockID)
		case "custom":
			if r.Custom == nil {
				return nil, fmt.Errorf("resolve: custom choice for %q requires custom block", r.BlockID)
			}
			blk := cloneDocBlock(r.Custom)
			blk.ID = r.BlockID
			if blk.ParentID == "" {
				blk.ParentID = cp.RootID
			}
			blk.Version = maxInt(c.OursVersion, c.TheirsVersion) + 1
			cp.Blocks[r.BlockID] = blk
		default:
			return nil, fmt.Errorf("resolve: unsupported choice %q for block %q", r.Choice, r.BlockID)
		}
	}

	cp.Normalize()
	breakParentCycles(cp, cp.RootID)
	if err := resolveSiblingSortKeyCollisions(cp); err != nil {
		return nil, err
	}
	cp.Version++
	cp.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if err := cp.Validate(); err != nil {
		return nil, err
	}
	return cp, nil
}

func mergeStringField(baseVal, oursVal, theirsVal string) string {
	if oursVal != baseVal && theirsVal == baseVal {
		return oursVal
	}
	if theirsVal != baseVal && oursVal == baseVal {
		return theirsVal
	}
	if oursVal != "" {
		return oursVal
	}
	return theirsVal
}

func cloneDocBlock(b *DocBlock) *DocBlock {
	if b == nil {
		return nil
	}
	raw, err := json.Marshal(b)
	if err != nil {
		cp := *b
		return &cp
	}
	var cp DocBlock
	if err := json.Unmarshal(raw, &cp); err != nil {
		val := *b
		return &val
	}
	return &cp
}

func blockContentSignature(b *DocBlock) string {
	if b == nil {
		return ""
	}
	payload := struct {
		Type        BlockType      `json:"type"`
		Props       map[string]any `json:"props,omitempty"`
		Inlines     []Inline       `json:"inlines,omitempty"`
		Rows        []TableRow     `json:"rows,omitempty"`
		ExplicitID  bool           `json:"explicit_id,omitempty"`
		Passthrough map[string]any `json:"passthrough,omitempty"`
	}{
		Type:        b.Type,
		Props:       b.Props,
		Inlines:     b.Inlines,
		Rows:        b.Rows,
		ExplicitID:  b.ExplicitID,
		Passthrough: b.Passthrough,
	}
	raw, _ := json.Marshal(payload)
	return string(raw)
}

func blockContentEqual(a, b *DocBlock) bool {
	return blockContentSignature(a) == blockContentSignature(b)
}

func blocksSemanticallyEqual(a, b *DocBlock) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.ParentID != b.ParentID || a.SortKey != b.SortKey {
		return false
	}
	return blockContentEqual(a, b)
}

func breakParentCycles(doc *DocDocument, rootID string) {
	ids := make([]string, 0, len(doc.Blocks))
	for id := range doc.Blocks {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		seen := map[string]bool{id: true}
		cur := doc.Blocks[id]
		for cur != nil && cur.ParentID != rootID {
			if seen[cur.ParentID] {
				cur.ParentID = rootID
				break
			}
			seen[cur.ParentID] = true
			next, ok := doc.Blocks[cur.ParentID]
			if !ok {
				cur.ParentID = rootID
				break
			}
			cur = next
		}
	}
}

func resolveSiblingSortKeyCollisions(doc *DocDocument) error {
	groups := make(map[string][]*DocBlock)
	for _, blk := range doc.Blocks {
		groups[blk.ParentID] = append(groups[blk.ParentID], blk)
	}
	for _, sibs := range groups {
		sort.Slice(sibs, func(i, j int) bool {
			if sibs[i].SortKey != sibs[j].SortKey {
				return sibs[i].SortKey < sibs[j].SortKey
			}
			return sibs[i].ID < sibs[j].ID
		})
		hasCollision := false
		for i := 1; i < len(sibs); i++ {
			if sibs[i].SortKey == sibs[i-1].SortKey || sibs[i].SortKey == "" {
				hasCollision = true
				break
			}
		}
		if !hasCollision && len(sibs) > 0 && sibs[0].SortKey != "" {
			continue
		}
		// Re-assign colliding segments deterministically with Fractional Indexing.
		newKeys, err := GenerateNKeysBetween("", "", len(sibs))
		if err != nil {
			return err
		}
		for i, blk := range sibs {
			blk.SortKey = newKeys[i]
		}
	}
	return nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
