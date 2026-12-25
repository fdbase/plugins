package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
)

// ToneIRMeta carries addressing metadata when compiling a board to L1 Tone IR.
type ToneIRMeta struct {
	BoardID string
	Title   string
	Space   string
	RelPath string
}

// ToneIRBundle contains the validated FDBase L1 tone.blocks/v1 document plus summary metadata.
type ToneIRBundle struct {
	ToneIR       map[string]any    `json:"tone_ir"`
	Mode         string            `json:"mode"`
	Summary      string            `json:"summary"`
	BlockCount   int               `json:"block_count"`
	FrameAnchors map[string]string `json:"frame_anchors"`
	References   []string          `json:"references"`
}

var (
	toneUnsafeTagRe    = regexp.MustCompile(`(?i)<\s*/?\s*(?:script|iframe|svg|object|embed)\b[^>]*>`)
	toneUnsafeSchemeRe = regexp.MustCompile(`(?i)(?:javascript|vbscript)\s*:|data\s*:\s*text/html`)
	toneUnsafeEventRe  = regexp.MustCompile(`(?i)\bon[a-z]{2,24}\s*=`)
)

// sanitizeToneText neutralizes any XSS-like token in user-provided canvas labels before
// embedding them into an L1 Tone IR document so ValidateToneIRDocument always passes safely.
func sanitizeToneText(s string) string {
	out := strings.TrimSpace(s)
	if out == "" {
		return ""
	}
	out = toneUnsafeTagRe.ReplaceAllString(out, "[sanitized]")
	out = toneUnsafeSchemeRe.ReplaceAllString(out, "[blocked-scheme]")
	out = toneUnsafeEventRe.ReplaceAllString(out, "attr_")
	// Secondary guard against partial tag openings like "<script" without closing ">".
	if extsdk.HasUnsafeToneIRPayload(out) {
		out = strings.NewReplacer("<", "‹", ">", "›", "=", "＝", ":", "：").Replace(out)
	}
	return out
}

// CompileExcalidrawToneIR compiles a `.excalidraw` freehand sketch into FDBase L1 `tone.blocks/v1`.
func CompileExcalidrawToneIR(doc *ExcalidrawDoc, meta ToneIRMeta) (*ToneIRBundle, error) {
	if doc == nil {
		return nil, errors.New("excalidraw document is nil")
	}
	space := meta.Space
	if space == "" {
		space = "workspace"
	}
	relPath := meta.RelPath
	if relPath == "" {
		relPath = "boards/sketch.excalidraw"
	}
	title := sanitizeToneText(meta.Title)
	if title == "" {
		title = "Excalidraw Whiteboard"
	}

	anchors := ExcalidrawFrameAnchors(space, relPath, doc)
	refs := ExtractFDBReferences(doc, nil)

	kindCounts := make(map[string]int)
	frameMembers := make(map[string]int)
	frameRows := make([]map[string]any, 0)
	refRows := make([]map[string]any, 0)
	outlineRows := make([]map[string]any, 0)
	edgeCount := 0
	activeCount := 0

	// Map containerId -> text so shape outline rows show human-readable labels.
	containerText := make(map[string]string)
	for _, el := range doc.Elements {
		if el.IsDeleted {
			continue
		}
		if el.Type == "text" && el.ContainerID != "" && strings.TrimSpace(el.Text) != "" {
			containerText[el.ContainerID] = strings.TrimSpace(el.Text)
		}
	}

	for _, el := range doc.Elements {
		if el.IsDeleted {
			continue
		}
		activeCount++
		kindCounts[el.Type]++
		if el.Type == "arrow" || el.Type == "line" {
			edgeCount++
		}
		if el.FrameID != "" {
			frameMembers[el.FrameID]++
		}
		if strings.HasPrefix(el.Link, extsdk.URIScheme) {
			label := containerText[el.ID]
			if label == "" {
				label = el.Text
			}
			if label == "" {
				label = el.Name
			}
			if label == "" {
				label = el.ID
			}
			refRows = append(refRows, map[string]any{
				"fld_node_id":    sanitizeToneText(el.ID),
				"fld_node_kind":  sanitizeToneText(el.Type),
				"fld_node_title": sanitizeToneText(label),
				"fld_target_uri": el.Link,
			})
		}
		if el.Type != "text" || el.ContainerID == "" {
			lbl := containerText[el.ID]
			if lbl == "" {
				lbl = el.Text
			}
			if lbl == "" {
				lbl = el.Name
			}
			if lbl == "" {
				lbl = el.ID
			}
			if len(outlineRows) < 60 {
				outlineRows = append(outlineRows, map[string]any{
					"fld_item_id":    sanitizeToneText(el.ID),
					"fld_item_type":  sanitizeToneText(el.Type),
					"fld_item_label": sanitizeToneText(truncateRunes(lbl, 80)),
					"fld_frame_id":   sanitizeToneText(el.FrameID),
				})
			}
		}
	}

	for _, el := range doc.Elements {
		if el.IsDeleted || el.Type != "frame" {
			continue
		}
		name := el.Name
		if name == "" {
			name = el.ID
		}
		frameRows = append(frameRows, map[string]any{
			"fld_frame_id":     sanitizeToneText(el.ID),
			"fld_frame_title":  sanitizeToneText(name),
			"fld_member_count": frameMembers[el.ID],
			"fld_anchor_uri":   anchors[el.ID],
		})
	}

	return buildValidatedToneIR(title, ModeExcalidraw, activeCount, len(frameRows), len(refs), edgeCount, kindCounts, frameRows, refRows, outlineRows, anchors, refs)
}

// CompileSpatialBoardToneIR compiles a `.fdbboard.json` spatial canvas into FDBase L1 `tone.blocks/v1`.
func CompileSpatialBoardToneIR(board *SpatialBoard, meta ToneIRMeta) (*ToneIRBundle, error) {
	if board == nil {
		return nil, errors.New("spatial board is nil")
	}
	space := meta.Space
	if space == "" {
		space = board.Space
	}
	if space == "" {
		space = "workspace"
	}
	relPath := meta.RelPath
	if relPath == "" {
		relPath = board.RelPath
	}
	if relPath == "" {
		relPath = "boards/canvas.fdbboard.json"
	}
	title := sanitizeToneText(meta.Title)
	if title == "" {
		title = sanitizeToneText(board.Title)
	}
	if title == "" {
		title = "Spatial Knowledge Canvas"
	}

	anchors := SpatialFrameAnchors(space, relPath, board.Frames)
	refs := ExtractFDBReferences(nil, board)

	kindCounts := make(map[string]int)
	frameMembers := make(map[string]int)
	refRows := make([]map[string]any, 0)
	outlineRows := make([]map[string]any, 0, len(board.Nodes))

	for _, n := range board.Nodes {
		kindCounts[n.Kind]++
		if n.FrameID != "" {
			frameMembers[n.FrameID]++
		}
		if strings.HasPrefix(n.TargetURI, extsdk.URIScheme) {
			refRows = append(refRows, map[string]any{
				"fld_node_id":    sanitizeToneText(n.ID),
				"fld_node_kind":  sanitizeToneText(n.Kind),
				"fld_node_title": sanitizeToneText(n.Title),
				"fld_target_uri": n.TargetURI,
			})
		}
		if len(outlineRows) < 60 {
			label := n.Title
			if n.Content != "" {
				label = label + " — " + truncateRunes(n.Content, 48)
			}
			outlineRows = append(outlineRows, map[string]any{
				"fld_item_id":    sanitizeToneText(n.ID),
				"fld_item_type":  sanitizeToneText(n.Kind),
				"fld_item_label": sanitizeToneText(truncateRunes(label, 90)),
				"fld_frame_id":   sanitizeToneText(n.FrameID),
			})
		}
	}

	frameRows := make([]map[string]any, 0, len(board.Frames))
	for _, f := range board.Frames {
		frameRows = append(frameRows, map[string]any{
			"fld_frame_id":     sanitizeToneText(f.ID),
			"fld_frame_title":  sanitizeToneText(f.Title),
			"fld_member_count": frameMembers[f.ID],
			"fld_anchor_uri":   anchors[f.ID],
		})
	}

	return buildValidatedToneIR(title, ModeSpatial, len(board.Nodes), len(board.Frames), len(refs), len(board.Edges), kindCounts, frameRows, refRows, outlineRows, anchors, refs)
}

func buildValidatedToneIR(
	title, mode string,
	itemCount, frameCount, refCount, edgeCount int,
	kindCounts map[string]int,
	frameRows, refRows, outlineRows []map[string]any,
	anchors map[string]string,
	refs []string,
) (*ToneIRBundle, error) {
	// Deterministic chart series sorted by kind name.
	kinds := make([]string, 0, len(kindCounts))
	for k := range kindCounts {
		kinds = append(kinds, k)
	}
	sort.Strings(kinds)
	chartSeries := make([]map[string]any, 0, len(kinds))
	for _, k := range kinds {
		chartSeries = append(chartSeries, map[string]any{
			"fld_kind":       sanitizeToneText(k),
			"fld_item_count": kindCounts[k],
		})
	}

	doc := map[string]any{
		"schema_version": extsdk.ToneBlocksSchemaVersionV1,
		"title":          title,
		"root": map[string]any{
			"id":   "wb_page",
			"type": "AppPage",
			"props": map[string]any{
				"subtitle": fmt.Sprintf("Mode: %s · Zero-WebView Mobile Fallback", mode),
				"mode":     mode,
			},
			"children": []any{
				map[string]any{
					"id":   "wb_kpis",
					"type": "MetricStrip",
					"binding": map[string]any{
						"metrics": []any{
							map[string]any{"field_key": "fld_element_count", "label": "图元/节点数", "value": itemCount},
							map[string]any{"field_key": "fld_frame_count", "label": "分组 Frame", "value": frameCount},
							map[string]any{"field_key": "fld_reference_count", "label": "fdb:// 引用", "value": refCount},
							map[string]any{"field_key": "fld_edge_count", "label": "连线关系", "value": edgeCount},
						},
					},
				},
				map[string]any{
					"id":   "wb_kind_chart",
					"type": "ChartBlock",
					"chart": map[string]any{
						"chart_type": "BreakdownBar",
						"title":      "画布构成分布",
					},
					"binding": map[string]any{
						"x_field_key": "fld_kind",
						"y_field_key": "fld_item_count",
					},
					"props": map[string]any{
						"series": chartSeries,
					},
				},
				map[string]any{
					"id":   "wb_tabs",
					"type": "TabsContainer",
					"children": []any{
						map[string]any{
							"id":   "wb_frames_grid",
							"type": "DataGridBlock",
							"binding": map[string]any{
								"columns": []any{
									map[string]any{"field_key": "fld_frame_id", "label": "Frame ID"},
									map[string]any{"field_key": "fld_frame_title", "label": "分组名称"},
									map[string]any{"field_key": "fld_member_count", "label": "包含项"},
									map[string]any{"field_key": "fld_anchor_uri", "label": "规范锚点 URI"},
								},
							},
							"props": map[string]any{
								"title": "Frame 分组清单",
								"rows":  frameRows,
							},
						},
						map[string]any{
							"id":   "wb_refs_grid",
							"type": "DataGridBlock",
							"binding": map[string]any{
								"columns": []any{
									map[string]any{"field_key": "fld_node_id", "label": "节点 ID"},
									map[string]any{"field_key": "fld_node_kind", "label": "类型"},
									map[string]any{"field_key": "fld_node_title", "label": "名称"},
									map[string]any{"field_key": "fld_target_uri", "label": "引用资源 URI"},
								},
							},
							"props": map[string]any{
								"title": "fdb:// 资源引用清单",
								"rows":  refRows,
							},
						},
						map[string]any{
							"id":   "wb_outline_grid",
							"type": "DataGridBlock",
							"binding": map[string]any{
								"columns": []any{
									map[string]any{"field_key": "fld_item_id", "label": "ID"},
									map[string]any{"field_key": "fld_item_type", "label": "类型"},
									map[string]any{"field_key": "fld_item_label", "label": "内容大纲"},
									map[string]any{"field_key": "fld_frame_id", "label": "所属分组"},
								},
							},
							"props": map[string]any{
								"title": "画布内容大纲",
								"rows":  outlineRows,
							},
						},
					},
				},
				map[string]any{
					"id":   "wb_export_svg",
					"type": "ExportDocButton",
					"action": map[string]any{
						"label":      "导出矢量 SVG 快照",
						"format":     "svg",
						"paper_size": "A4",
					},
				},
			},
		},
	}

	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("marshal tone ir: %w", err)
	}
	blockCount, err := extsdk.ValidateToneIRDocument(raw)
	if err != nil {
		return nil, fmt.Errorf("generated tone ir failed canonical validation: %w", err)
	}

	summary := fmt.Sprintf("白板「%s」（%s 模式）：%d 个图元/节点、%d 个分组 Frame、%d 条连线、%d 处 fdb:// 资源引用。",
		title, mode, itemCount, frameCount, edgeCount, refCount)
	return &ToneIRBundle{
		ToneIR:       doc,
		Mode:         mode,
		Summary:      summary,
		BlockCount:   blockCount,
		FrameAnchors: anchors,
		References:   refs,
	}, nil
}
