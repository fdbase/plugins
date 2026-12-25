package main

import (
	"strings"
	"testing"
)

func TestFractionalIndexing_OpenOfficeKitParityVectors(t *testing.T) {
	// Matches all 12 golden vectors from fdbase-open-office-kit/spec/parity-vectors.json
	cases := []struct {
		id        string
		a         string
		b         string
		expected  string
		expectErr bool
	}{
		{"fi-01-initial", "", "", "a0", false},
		{"fi-02-append", "a0", "", "a1", false},
		{"fi-03-prepend", "", "a0", "Zz", false},
		{"fi-04-between-adjacent-ints", "a0", "a1", "a0V", false},
		{"fi-05-between-non-adjacent-ints", "a0", "a2", "a1", false},
		{"fi-06-between-int-and-frac", "a0", "a0V", "a0F", false},
		{"fi-07-between-frac-and-next-int", "a0V", "a1", "a0k", false},
		{"fi-08-deep-subdivision", "a0", "a01", "a00V", false},
		{"fi-09-rollover-int-up", "az", "", "b00", false},
		{"fi-10-rollover-int-down", "", "Z0", "Yzz", false},
		{"fi-11-neg-inverted-order", "a2", "a1", "", true},
		{"fi-12-neg-trailing-zero", "a00", "a1", "", true},
	}

	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			got, err := GenerateKeyBetween(tc.a, tc.b)
			if tc.expectErr {
				if err == nil {
					t.Fatalf("expected error for (%q, %q), got %q", tc.a, tc.b, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.expected {
				t.Fatalf("GenerateKeyBetween(%q, %q) = %q, want %q", tc.a, tc.b, got, tc.expected)
			}
			if tc.a != "" && !(tc.a < got) {
				t.Fatalf("expected %q < %q", tc.a, got)
			}
			if tc.b != "" && !(got < tc.b) {
				t.Fatalf("expected %q < %q", got, tc.b)
			}
		})
	}

	keys, err := GenerateNKeysBetween("a0", "a1", 9)
	if err != nil {
		t.Fatalf("GenerateNKeysBetween failed: %v", err)
	}
	if len(keys) != 9 {
		t.Fatalf("expected 9 keys, got %d", len(keys))
	}
	prev := "a0"
	for _, k := range keys {
		if !(prev < k) || !(k < "a1") {
			t.Fatalf("key %q broke strict order between %q and a1", k, prev)
		}
		prev = k
	}
}

func TestBlockAnchorURI_AndFdbURIPolarityVectors(t *testing.T) {
	uri, err := BlockAnchorURI("product", "docs/spec.fdbdoc.md", "blk_a1b2c3")
	if err != nil {
		t.Fatalf("BlockAnchorURI failed: %v", err)
	}
	want := "fdb://product/vfs/file/docs/spec.fdbdoc.md#block:blk_a1b2c3"
	if uri != want {
		t.Fatalf("got %q, want %q", uri, want)
	}

	parsed, err := ParseFdbURI(uri)
	if err != nil {
		t.Fatalf("ParseFdbURI failed: %v", err)
	}
	if parsed.Space != "product" || parsed.Provider != "vfs" || parsed.Kind != "file" || parsed.ResourceID != "docs/spec.fdbdoc.md" || parsed.AnchorKind != AnchorBlock || parsed.AnchorTarget != "blk_a1b2c3" {
		t.Fatalf("unexpected parsed URI: %+v", parsed)
	}

	// Negative traversal / malformed vectors
	badURIs := []string{
		"fdb://eng/vfs/file/a/../secret.md#block:b1",
		"fdb://eng/vfs/file/%2e%2e/secret.md",
		"fdb://eng/vfs/file/safe:..:escape",
		"fdb://eng/vfs/file/a.md#block:b1#extra",
		"fdb://finance/vfs/file/q4.fdbsheet.json#sheet:Summary!INVALID",
		"fdb://eng/vfs/file/a.md#block:",
		"https://example.com/vfs/file/a.md",
	}
	for _, bad := range badURIs {
		if err := ValidateFdbURI(bad); err == nil {
			t.Fatalf("expected error for invalid URI %q", bad)
		}
	}

	if _, err := BlockAnchorURI("eng", "../etc/passwd", "blk_1"); err == nil {
		t.Fatalf("expected BlockAnchorURI to reject path traversal")
	}
	if _, err := BlockAnchorURI("eng", "docs/a.md", ""); err == nil {
		t.Fatalf("expected BlockAnchorURI to reject empty blkID")
	}
}

func TestFdbDocMarkdown_GoldenRoundTripAndNegatives(t *testing.T) {
	// Golden vector md-01-full-fdbdoc-roundtrip from open-office-kit/spec/parity-vectors.json
	mdFull := "---\nfdb_schema: fdb.docir/v2\ndoc_id: doc_01J9X4DEMO\ntitle: Q3 Product Architecture Review\nlanguage: zh-CN\n---\n\n" +
		"## Core Decisions <!-- #blk_a1b2c3 -->\n\n" +
		"Plain paragraph with **bold**, *italic*, `inline_code`, and [FDBase](fdb://eng/vfs/file/readme.md#block:blk_intro).\n\n" +
		":::callout{tone=\"warning\" icon=\"alert\" id=\"blk_c4d5e6\"}\nSupports nested rich blocks:\n\n- Zero Node.js hard runtime dependency\n- All embedded tables use `fld_*` immutable keys\n:::\n\n" +
		":::columns{ratios=\"60,40\" id=\"blk_colset_1\"}\n::::column\n### Left Column Milestones\n\n- [x] Freeze Go and TS parity vectors\n- [ ] Enable V1 collaborative channel\n::::\n::::column\n:::toggle{summary=\"Performance Targets\" open=\"false\" id=\"blk_tog_1\"}\n| Scenario | Target P95 |\n| --- | --- |\n| 1,000 blocks paint | < 120 ms |\n| CJK IME keystroke | < 16 ms |\n:::\n::::\n:::\n\n" +
		":::embed{uri=\"fdb://eng/tables/view/tbl_roadmap\" height=\"420\" id=\"blk_emb_1\"}\n> [Embedded Kanban: Q3 Roadmap]\n:::\n\n" +
		"```go\npackage main\n\nfunc main() {}\n```\n"

	doc, err := ParseFdbDocMarkdown(mdFull)
	if err != nil {
		t.Fatalf("ParseFdbDocMarkdown(mdFull) failed: %v", err)
	}

	top := doc.ChildrenOf(RootBlockID)
	wantTypes := []BlockType{BlockHeading, BlockParagraph, BlockCallout, BlockColumns, BlockResourceEmbed, BlockCode}
	if len(top) != len(wantTypes) {
		t.Fatalf("expected %d top-level blocks, got %d", len(wantTypes), len(top))
	}
	for i, wt := range wantTypes {
		if top[i].Type != wt {
			t.Fatalf("top[%d].Type = %q, want %q", i, top[i].Type, wt)
		}
	}
	if top[0].ID != "blk_a1b2c3" || !top[0].ExplicitID {
		t.Fatalf("expected heading ID blk_a1b2c3 explicit, got %+v", top[0])
	}

	// Deterministic lossless round-trip
	serialized, err := SerializeFdbDocMarkdown(doc)
	if err != nil {
		t.Fatalf("SerializeFdbDocMarkdown failed: %v", err)
	}
	if serialized != mdFull {
		t.Fatalf("round-trip mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", serialized, mdFull)
	}

	// Validate fdb.docir/v2 Envelope projection & reverse conversion
	env := doc.ToDocIREnvelope()
	if err := ValidateDocIREnvelope(env); err != nil {
		t.Fatalf("ToDocIREnvelope invalid: %v", err)
	}
	if env.Schema != DocIRSchemaV2 || env.Modality != DocIRModalityDocument || len(env.Body.Blocks) != 6 {
		t.Fatalf("unexpected envelope: %+v", env)
	}
	rebuilt, err := FromDocIREnvelope(env)
	if err != nil {
		t.Fatalf("FromDocIREnvelope failed: %v", err)
	}
	if len(rebuilt.Blocks) != len(doc.Blocks) {
		t.Fatalf("rebuilt block count %d != original %d", len(rebuilt.Blocks), len(doc.Blocks))
	}

	// Golden vector md-02-plain-gfm-unanchored stays 100% clean without injected comments
	mdPlain := "# Getting Started\n\nHello **open-office-kit**.\n\n> Clean-room pure Apache-2.0 foundation.\n\n---\n\n1. Install package\n2. Run parity tests\n"
	plainDoc, err := ParseFdbDocMarkdown(mdPlain)
	if err != nil {
		t.Fatalf("ParseFdbDocMarkdown(mdPlain) failed: %v", err)
	}
	plainOut, err := SerializeFdbDocMarkdown(plainDoc)
	if err != nil {
		t.Fatalf("SerializeFdbDocMarkdown(plainDoc) failed: %v", err)
	}
	if plainOut != mdPlain {
		t.Fatalf("plain GFM round-trip mismatch:\n--- GOT ---\n%s\n--- WANT ---\n%s", plainOut, mdPlain)
	}
	if strings.Contains(plainOut, "<!-- #") {
		t.Fatalf("plain GFM should not have injected anchor comments")
	}

	// Negatives: md-03 unclosed directive, md-04 traversal embed URI, unclosed code block
	if _, err := ParseFdbDocMarkdown(":::callout{tone=\"info\" id=\"blk_open\"}\nMissing closing fence.\n"); err == nil || !strings.Contains(err.Error(), "unclosed") {
		t.Fatalf("expected unclosed directive error, got %v", err)
	}
	if _, err := ParseFdbDocMarkdown(":::embed{uri=\"fdb://eng/vfs/file/../../etc/passwd\" id=\"blk_bad\"}\n> bad\n:::\n"); err == nil || !strings.Contains(err.Error(), "uri") {
		t.Fatalf("expected invalid embed uri error, got %v", err)
	}
	if _, err := ParseFdbDocMarkdown("```go\nunclosed"); err == nil {
		t.Fatalf("expected unclosed code fence error")
	}
}

func TestApplyBlockPatches_AndOutline(t *testing.T) {
	doc := DefaultSampleDoc()
	outline := ExtractOutline(doc)
	if len(outline) < 4 {
		t.Fatalf("expected >= 4 headings in sample doc outline, got %d", len(outline))
	}
	if !strings.HasPrefix(outline[0].AnchorURI, "fdb://eng/vfs/file/docs/q3-arch-review.fdbdoc.md#block:") {
		t.Fatalf("unexpected outline anchor uri: %q", outline[0].AnchorURI)
	}

	// Patch: replace heading, insert_after, move_block, delete_block
	patched, err := ApplyBlockPatches(doc, PatchBlocksRequest{
		BaseVersion: doc.Version,
		Ops: []BlockPatchOp{
			{
				Op:       "replace_block",
				BlockID:  "blk_h2_plan",
				Markdown: "## 里程碑与性能 SLA（已更新） <!-- #blk_h2_plan -->",
			},
			{
				Op:       "insert_after",
				AfterID:  "blk_h1_title",
				BlockID:  "blk_inserted_note",
				Markdown: "新增的块级补丁说明段落。",
			},
			{
				Op:       "move_block",
				BlockID:  "blk_emb_roadmap",
				BeforeID: "blk_h2_embed",
			},
		},
	})
	if err != nil {
		t.Fatalf("ApplyBlockPatches failed: %v", err)
	}
	if patched.Version != doc.Version+1 {
		t.Fatalf("expected version %d, got %d", doc.Version+1, patched.Version)
	}
	if _, ok := patched.Blocks["blk_inserted_note"]; !ok {
		t.Fatalf("expected inserted block blk_inserted_note")
	}
	if txt := plainTextOfInlines(patched.Blocks["blk_h2_plan"].Inlines); !strings.Contains(txt, "已更新") {
		t.Fatalf("expected updated heading text, got %q", txt)
	}

	// Optimistic lock mismatch must fail
	if _, err := ApplyBlockPatches(patched, PatchBlocksRequest{
		BaseVersion: 1,
		Ops:         []BlockPatchOp{{Op: "set_meta", Title: "Stale"}},
	}); err == nil || !strings.Contains(err.Error(), "version_conflict") {
		t.Fatalf("expected version_conflict error, got %v", err)
	}

	// Prevent cyclic move of parent into its own descendant
	if _, err := ApplyBlockPatches(patched, PatchBlocksRequest{
		Ops: []BlockPatchOp{{Op: "move_block", BlockID: "blk_cols_main", ParentID: "blk_tog_sla"}},
	}); err == nil || !strings.Contains(err.Error(), "descendant") {
		t.Fatalf("expected descendant cycle rejection, got %v", err)
	}
}
