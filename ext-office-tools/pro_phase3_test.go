package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/fdbase/fdbase/server/pkg/extsdk"
	"github.com/fdbase/fdbase/server/pkg/extsdk/wireclient"
)

func invokeOfficeTool(t *testing.T, plug *Plugin, toolName string, args map[string]any) *extsdk.ToolResult {
	t.Helper()
	argBytes, err := json.Marshal(args)
	if err != nil {
		t.Fatalf("marshal args: %v", err)
	}
	params, err := json.Marshal(extsdk.ToolInvocation{
		ToolName:  toolName,
		Arguments: argBytes,
	})
	if err != nil {
		t.Fatalf("marshal invocation: %v", err)
	}
	raw, rpcErr := plug.Dispatch(context.Background(), wireclient.MethodToolInvoke, params)
	if rpcErr != nil {
		t.Fatalf("tool %s rpc error: %v", toolName, rpcErr)
	}
	var res extsdk.ToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("unmarshal tool %s result: %v", toolName, err)
	}
	return &res
}

func TestCorporatePresetLibrary_AllFourPresets_TypstAndDocx(t *testing.T) {
	specs := ListPresetSpecs()
	if len(specs) != 4 {
		t.Fatalf("expected 4 corporate presets, got %d", len(specs))
	}

	cases := []struct {
		name           string
		req            RenderPresetDocRequest
		wantTypstParts []string
		wantDocxParts  []string
	}{
		{
			name: "corp_standard",
			req: RenderPresetDocRequest{
				Preset:         PresetCorpStandard,
				Title:          "信息安全分级管理规范",
				DocCode:        "SEC-SOP-2026-09",
				Version:        "v2.1",
				Department:     "安全合规部",
				Author:         "张明",
				Classification: "内部受控",
				Summary:        "明确研发与运维全链路零信任访问控制基线。",
			},
			wantTypstParts: []string{"SEC-SOP-2026-09", "信息安全分级管理规范", "安全合规部", "v2.1"},
			wantDocxParts:  []string{"SEC-SOP-2026-09", "信息安全分级管理规范", "安全合规部"},
		},
		{
			name: "gov_redhead",
			req: RenderPresetDocRequest{
				Preset:      PresetGovRedhead,
				IssuingOrg:  "星核创智科技有限公司文件",
				DocNumber:   "星核发〔2026〕18号",
				Signer:      "李华",
				Title:       "关于全面推行数字办公母版标准的通知",
				Addressee:   "各事业部、各职能中心：",
				Attachments: []string{"企业公文排版规范（2026版）"},
				CCOrgs:      []string{"董事会办公室", "法务合规部"},
			},
			wantTypstParts: []string{"星核创智科技有限公司文件", "星核发〔2026〕18号", "签发人：李华", "#C8102E", "#line(length: 100%, stroke: 2.2pt"},
			wantDocxParts:  []string{"星核创智科技有限公司文件", "星核发〔2026〕18号", "签发人：李华", "thickThinSmallGap", "C8102E"},
		},
		{
			name: "bid_proposal",
			req: RenderPresetDocRequest{
				Preset:      PresetBidProposal,
				ProjectName: "某省政务知识库升级采购项目",
				TenderCode:  "ZFCG-2026-088",
				BidderName:  "星核创智科技有限公司",
				LegalRep:    "王强",
				Currency:    "CNY",
				GrandTotal:  "1,280,000.00",
				PricingItems: []PresetPricingItem{
					{Item: "企业知识库底座", Spec: "集群版", Qty: "1 套", UnitPrice: "980,000.00", Subtotal: "980,000.00"},
					{Item: "三年维保服务", Spec: "7x24 SLA", Qty: "3 年", UnitPrice: "100,000.00", Subtotal: "300,000.00"},
				},
			},
			wantTypstParts: []string{"ZFCG-2026-088", "某省政务知识库升级采购项目", "#pagebreak()", "第一章 资格审查与企业资质证明", "第三章 商务报价清单", "1,280,000.00"},
			wantDocxParts:  []string{"ZFCG-2026-088", "某省政务知识库升级采购项目", `<w:br w:type="page"/>`, "第三章 商务报价清单", "1,280,000.00"},
		},
		{
			name: "financial_brief",
			req: RenderPresetDocRequest{
				Preset:      PresetFinancialBrief,
				Period:      "2026 Q3",
				CompanyName: "星核集团财务部",
				KPICards: []PresetKPICard{
					{Label: "季度营收", Value: "¥5,600万", Delta: "+22.4% YoY"},
					{Label: "净利润率", Value: "19.2%", Delta: "+1.8pt"},
				},
				RiskAlerts: []string{"海外汇率波动影响约 1.2% 毛利。"},
				Outlook:    "Q4 冲刺企业大客户续费率 125% NRR。",
			},
			wantTypstParts: []string{"2026 Q3", "星核集团财务部", "¥5,600万", "19.2%", "风险预警与关注事项"},
			wantDocxParts:  []string{"2026 Q3", "星核集团财务部", "¥5,600万", "19.2%", "风险预警与关注事项"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res, err := RenderPresetDocument(context.Background(), tc.req, TypstExecOptions{})
			if err != nil {
				t.Fatalf("RenderPresetDocument(%s): %v", tc.name, err)
			}
			if err := ValidateSafeTypstSource(res.TypstSource); err != nil {
				t.Fatalf("ValidateSafeTypstSource failed: %v", err)
			}
			for _, want := range tc.wantTypstParts {
				if !strings.Contains(res.TypstSource, want) {
					t.Errorf("preset %s typst missing %q", tc.name, want)
				}
			}

			// Verify .docx archive passes Zip-Bomb guardrails, XML well-formedness, and 90/10 fidelity triage.
			arch, err := OpenSafeZip(res.DocxBytes, DefaultZipLimits())
			if err != nil {
				t.Fatalf("OpenSafeZip(%s): %v", tc.name, err)
			}
			docXML := string(arch.Files["word/document.xml"])
			for _, want := range tc.wantDocxParts {
				if !strings.Contains(docXML, want) {
					t.Errorf("preset %s word/document.xml missing %q", tc.name, want)
				}
			}
			rep, err := InspectOfficeFidelity(res.DocxBytes, res.DocxFilename, DefaultZipLimits())
			if err != nil {
				t.Fatalf("InspectOfficeFidelity(%s): %v", tc.name, err)
			}
			if rep.Format != "docx" || rep.RecommendedRoute != RouteWashAndLive {
				t.Fatalf("expected clean wash_and_live docx for preset %s, got %+v", tc.name, rep)
			}
		})
	}
}

func TestCorporatePresetLibrary_TypstInjectionAndInvalidPreset(t *testing.T) {
	// Malicious Typst directives inside user fields must be neutralized and pass ValidateSafeTypstSource.
	res, err := RenderPresetDocument(context.Background(), RenderPresetDocRequest{
		Preset:  PresetCorpStandard,
		Title:   `Normal #read("/etc/passwd")`,
		Summary: `#import "@preview/evil:0.1.0": * and #eval("1+1")`,
		Sections: []PresetSectionSpec{
			{
				Heading:    `Sec #image("/etc/hosts")`,
				Paragraphs: []string{`Body with #include("secret.typ") and <xml>&"quotes"`},
			},
		},
	}, TypstExecOptions{})
	if err != nil {
		t.Fatalf("RenderPresetDocument with injection strings should neutralize safely, got err: %v", err)
	}
	if err := ValidateSafeTypstSource(res.TypstSource); err != nil {
		t.Fatalf("neutralized typst source failed safety validation: %v", err)
	}
	if _, err := OpenSafeZip(res.DocxBytes, DefaultZipLimits()); err != nil {
		t.Fatalf("docx with special XML chars failed zip/xml validation: %v", err)
	}

	// Unsupported preset must fail cleanly.
	if _, err := RenderPresetDocument(context.Background(), RenderPresetDocRequest{Preset: "unknown_preset"}, TypstExecOptions{}); err == nil {
		t.Fatal("expected error for unsupported preset")
	}
}

func TestPDFWatermark_IncrementalUpdateVisibleAndBlindHMAC(t *testing.T) {
	origPDF := BuildMinimalValidPDF("Q4 Board Report", "Confidential Revenue Summary")
	if err := ValidatePDFStructure(origPDF); err != nil {
		t.Fatalf("BuildMinimalValidPDF invalid: %v", err)
	}

	secret := "corp-top-secret-hmac-key-2026"
	wmRes, err := WatermarkPDF(origPDF, PDFWatermarkRequest{
		VisibleText: "CONFIDENTIAL - TENANT ACME",
		TenantID:    "tenant-acme",
		UserID:      "usr-9527",
		DocumentID:  "doc-q4-board",
		Label:       "INTERNAL-ONLY",
		Secret:      secret,
		IssuedAt:    "2026-12-25T10:00:00Z",
	})
	if err != nil {
		t.Fatalf("WatermarkPDF: %v", err)
	}

	// Strict ISO 32000 Incremental Update invariant: original bytes untouched bit-for-bit!
	if !wmRes.OriginalPreserved || !bytes.HasPrefix(wmRes.PDFBytes, origPDF) {
		t.Fatal("ISO 32000 incremental update violated: original PDF bytes were modified")
	}
	if err := ValidatePDFStructure(wmRes.PDFBytes); err != nil {
		t.Fatalf("watermarked PDF failed structural validation: %v", err)
	}
	if !wmRes.VisibleApplied || wmRes.PagesWatermarked != 1 {
		t.Fatalf("expected visible watermark applied to 1 page, got applied=%v pages=%d note=%q",
			wmRes.VisibleApplied, wmRes.PagesWatermarked, wmRes.VisibleNote)
	}
	if !bytes.Contains(wmRes.PDFBytes, []byte("CONFIDENTIAL - TENANT ACME")) {
		t.Fatal("expected visible watermark text stream in incremental update")
	}
	if !bytes.Contains(wmRes.PDFBytes, []byte("/FDBaseWatermark")) {
		t.Fatal("expected /FDBaseWatermark object in incremental update")
	}

	// Extract & verify with correct secret -> verified=true.
	extracted, err := ExtractPDFBlindWatermark(wmRes.PDFBytes, secret)
	if err != nil {
		t.Fatalf("ExtractPDFBlindWatermark: %v", err)
	}
	if !extracted.Verified || !extracted.KeyedHMAC || extracted.Algorithm != WatermarkAlgorithmHMAC {
		t.Fatalf("expected verified HMAC blind watermark, got %+v", extracted)
	}
	if extracted.Payload.TenantID != "tenant-acme" || extracted.Payload.UserID != "usr-9527" || extracted.Payload.DocumentID != "doc-q4-board" {
		t.Fatalf("unexpected blind watermark payload: %+v", extracted.Payload)
	}
	if extracted.SourceSHA256 != sha256Hex(origPDF) {
		t.Fatalf("source sha256 mismatch: got %s want %s", extracted.SourceSHA256, sha256Hex(origPDF))
	}

	// Extract with WRONG secret -> verified=false!
	wrongExtracted, err := ExtractPDFBlindWatermark(wmRes.PDFBytes, "wrong-secret")
	if err != nil {
		t.Fatalf("ExtractPDFBlindWatermark(wrong secret): %v", err)
	}
	if wrongExtracted.Verified {
		t.Fatal("expected blind watermark verification to FAIL with wrong HMAC secret")
	}

	// Non-PDF input rejected cleanly.
	if _, err := WatermarkPDF([]byte("NOT A PDF"), PDFWatermarkRequest{Label: "x"}); !errors.Is(err, ErrInvalidPDF) {
		t.Fatalf("expected ErrInvalidPDF for non-PDF bytes, got %v", err)
	}
}

func TestEd25519DocumentSeal_DetachedAndEmbedded_1ByteTamperFails(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	privSeedB64 := base64.StdEncoding.EncodeToString(priv.Seed())
	pubB64 := base64.StdEncoding.EncodeToString(pub)

	t.Run("detached_seal_on_docx_and_1byte_tamper_detection", func(t *testing.T) {
		presetRes, err := RenderPresetDocument(context.Background(), RenderPresetDocRequest{
			Preset: PresetGovRedhead,
			Format: "docx",
		}, TypstExecOptions{})
		if err != nil {
			t.Fatalf("RenderPresetDocument: %v", err)
		}
		docxBytes := presetRes.DocxBytes

		signRes, err := SignDocument(docxBytes, SignDocumentRequest{
			Filename:         "redhead-notice.docx",
			MimeType:         mimeDocx,
			Signer:           "星核总办电子印章",
			Reason:           "正式发文签发",
			PrivateKeyBase64: privSeedB64,
		})
		if err != nil {
			t.Fatalf("SignDocument: %v", err)
		}
		if signRes.EphemeralKey || signRes.PublicKeyBase64 != pubB64 {
			t.Fatalf("unexpected key metadata: ephemeral=%v pub=%s", signRes.EphemeralKey, signRes.PublicKeyBase64)
		}

		// Clean verification must PASS.
		ver, err := VerifyDocument(docxBytes, VerifyDocumentRequest{
			SealJSON:                signRes.SealJSON,
			ExpectedPublicKeyBase64: pubB64,
		})
		if err != nil {
			t.Fatalf("VerifyDocument: %v", err)
		}
		if !ver.Valid || !ver.HashMatch || !ver.SizeMatch || !ver.SignatureValid || !ver.PublicKeyMatch {
			t.Fatalf("expected valid verification, got %+v", ver)
		}

		// Tamper 1 single bit in the middle of the .docx -> MUST FAIL!
		tampered := append([]byte(nil), docxBytes...)
		tampered[len(tampered)/2] ^= 0x01
		verTampered, err := VerifyDocument(tampered, VerifyDocumentRequest{
			SealJSON:                signRes.SealJSON,
			ExpectedPublicKeyBase64: pubB64,
		})
		if err != nil {
			t.Fatalf("VerifyDocument(tampered): %v", err)
		}
		if verTampered.Valid || verTampered.HashMatch {
			t.Fatalf("expected 1-byte tampered docx to FAIL verification, got %+v", verTampered)
		}

		// Tamper 1 field in .fdbseal.json (signer name) -> MUST FAIL!
		tamperedSeal := bytes.Replace(signRes.SealJSON, []byte("星核总办电子印章"), []byte("伪造印章单位XX"), 1)
		verBadSeal, err := VerifyDocument(docxBytes, VerifyDocumentRequest{
			SealJSON: tamperedSeal,
		})
		if err != nil {
			t.Fatalf("VerifyDocument(tampered seal): %v", err)
		}
		if verBadSeal.Valid || verBadSeal.SignatureValid {
			t.Fatalf("expected tampered .fdbseal.json to FAIL verification, got %+v", verBadSeal)
		}

		// Key substitution attack: attacker re-signs with a rogue key while verifier pins expected public key -> MUST FAIL!
		rogueSign, err := SignDocument(tampered, SignDocumentRequest{
			Filename: "redhead-notice.docx",
			Signer:   "Rogue",
		})
		if err != nil {
			t.Fatalf("rogue SignDocument: %v", err)
		}
		verRogue, err := VerifyDocument(tampered, VerifyDocumentRequest{
			SealJSON:                rogueSign.SealJSON,
			ExpectedPublicKeyBase64: pubB64,
		})
		if err != nil {
			t.Fatalf("VerifyDocument(rogue key): %v", err)
		}
		if verRogue.Valid || verRogue.PublicKeyMatch {
			t.Fatalf("expected key-substitution attack to FAIL verification, got %+v", verRogue)
		}
	})

	t.Run("embedded_pdf_seal_with_blind_watermark_and_1byte_tamper_anywhere", func(t *testing.T) {
		origPDF := BuildMinimalValidPDF("Contract 2026-001", "Amount: 1,280,000 CNY")
		wmSecret := "wm-hmac-secret-99"
		wmRes, err := WatermarkPDF(origPDF, PDFWatermarkRequest{
			VisibleText: "FDBASE VERIFIED",
			TenantID:    "org-1",
			UserID:      "u-42",
			DocumentID:  "contract-001",
			Secret:      wmSecret,
		})
		if err != nil {
			t.Fatalf("WatermarkPDF: %v", err)
		}

		signRes, err := SignDocument(wmRes.PDFBytes, SignDocumentRequest{
			Filename:         "contract-001.pdf",
			MimeType:         mimePDF,
			Signer:           "Legal Seal",
			Reason:           "Final Execution",
			PrivateKeyBase64: privSeedB64,
			EmbedInPDF:       true,
		})
		if err != nil {
			t.Fatalf("SignDocument(EmbedInPDF): %v", err)
		}
		if !signRes.EmbeddedInPDF || !signRes.OriginalPreserved {
			t.Fatalf("expected embedded PDF preserving watermarked bytes, got %+v", signRes)
		}
		if err := ValidatePDFStructure(signRes.EmbeddedPDFBytes); err != nil {
			t.Fatalf("embedded sealed PDF failed structural check: %v", err)
		}

		// Self-contained verification (no detached seal JSON needed!) + blind watermark check.
		ver, err := VerifyDocument(signRes.EmbeddedPDFBytes, VerifyDocumentRequest{
			ExpectedPublicKeyBase64: pubB64,
			WatermarkSecret:         wmSecret,
		})
		if err != nil {
			t.Fatalf("VerifyDocument(embedded): %v", err)
		}
		if !ver.Valid || ver.Mode != "embedded_pdf_seal" || !ver.IncrementalIntact || !ver.HashMatch || !ver.SignatureValid {
			t.Fatalf("expected valid embedded PDF verification, got %+v", ver)
		}
		if ver.BlindWatermark == nil || !ver.BlindWatermark.Verified || ver.BlindWatermark.Payload.UserID != "u-42" {
			t.Fatalf("expected verified blind watermark alongside seal, got %+v", ver.BlindWatermark)
		}

		// Tamper 1 byte in original content region -> MUST FAIL!
		tamperBody := append([]byte(nil), signRes.EmbeddedPDFBytes...)
		idx := bytes.Index(tamperBody, []byte("1,280,000"))
		if idx < 0 {
			t.Fatal("failed to locate amount in test PDF")
		}
		tamperBody[idx] = '9'
		verTamperBody, _ := VerifyDocument(tamperBody, VerifyDocumentRequest{ExpectedPublicKeyBase64: pubB64})
		if verTamperBody.Valid || verTamperBody.HashMatch {
			t.Fatalf("expected 1-byte body tamper on embedded sealed PDF to FAIL, got %+v", verTamperBody)
		}

		// Append 1 trailing byte after %%EOF -> MUST FAIL incremental integrity check!
		tamperTail := append(append([]byte(nil), signRes.EmbeddedPDFBytes...), ' ')
		verTamperTail, _ := VerifyDocument(tamperTail, VerifyDocumentRequest{ExpectedPublicKeyBase64: pubB64})
		if verTamperTail.Valid || verTamperTail.IncrementalIntact {
			t.Fatalf("expected 1-byte trailing append on embedded sealed PDF to FAIL, got %+v", verTamperTail)
		}
	})
}

func TestPhase3Tools_WireDispatchAndHTTPRoutes(t *testing.T) {
	plug, err := NewPlugin(Config{Token: "test-secret-token"})
	if err != nil {
		t.Fatalf("NewPlugin: %v", err)
	}
	defer plug.Close()

	// 1. office.render_preset_doc tool
	presetOut := invokeOfficeTool(t, plug, ToolRenderPresetDoc, map[string]any{
		"preset":      PresetGovRedhead,
		"format":      "both",
		"issuing_org": "测试集团文件",
		"doc_number":  "测发〔2026〕9号",
	})
	if presetOut.IsError {
		t.Fatalf("render_preset_doc error: %s", presetOut.Content)
	}
	var presetPayload map[string]any
	if err := json.Unmarshal(presetOut.Data, &presetPayload); err != nil {
		t.Fatalf("unmarshal preset payload: %v", err)
	}
	if presetPayload["preset"] != PresetGovRedhead || presetPayload["docx_base64"] == "" || presetPayload["typst_source"] == "" {
		t.Fatalf("unexpected preset payload keys: %v", presetPayload)
	}

	// 2. office.watermark_pdf tool (apply + extract)
	rawPDF := BuildMinimalValidPDF("Board Minutes", "Approved 2026 Budget")
	wmOut := invokeOfficeTool(t, plug, ToolWatermarkPDF, map[string]any{
		"filename":       "minutes.pdf",
		"content_base64": base64.StdEncoding.EncodeToString(rawPDF),
		"visible_text":   "INTERNAL DRAFT",
		"tenant_id":      "t-01",
		"user_id":        "u-07",
		"secret":         "hmac-key-xyz",
	})
	if wmOut.IsError {
		t.Fatalf("watermark_pdf error: %s", wmOut.Content)
	}
	var wmPayload map[string]any
	_ = json.Unmarshal(wmOut.Data, &wmPayload)
	wmB64, _ := wmPayload["content_base64"].(string)
	if wmB64 == "" {
		t.Fatal("missing watermarked content_base64")
	}

	extractOut := invokeOfficeTool(t, plug, ToolWatermarkPDF, map[string]any{
		"action":         "extract",
		"content_base64": wmB64,
		"secret":         "hmac-key-xyz",
	})
	if extractOut.IsError {
		t.Fatalf("watermark_pdf extract error: %s", extractOut.Content)
	}
	if !strings.Contains(string(extractOut.Data), `"verified":true`) {
		t.Fatalf("expected verified blind watermark extract, got %s", string(extractOut.Data))
	}

	// 3. office.sign_document + office.verify_document tools
	signOut := invokeOfficeTool(t, plug, ToolSignDocument, map[string]any{
		"filename":       "minutes.pdf",
		"content_base64": wmB64,
		"signer":         "Corporate Notary",
		"embed_in_pdf":   true,
	})
	if signOut.IsError {
		t.Fatalf("sign_document error: %s", signOut.Content)
	}
	var signPayload map[string]any
	_ = json.Unmarshal(signOut.Data, &signPayload)
	sealedPDFB64, _ := signPayload["content_base64"].(string)
	pubB64, _ := signPayload["public_key_base64"].(string)

	verifyOut := invokeOfficeTool(t, plug, ToolVerifyDocument, map[string]any{
		"content_base64":             sealedPDFB64,
		"expected_public_key_base64": pubB64,
		"watermark_secret":           "hmac-key-xyz",
	})
	if verifyOut.IsError {
		t.Fatalf("verify_document error: %s", verifyOut.Content)
	}
	var verifyPayload VerifyDocumentResult
	if err := json.Unmarshal(verifyOut.Data, &verifyPayload); err != nil {
		t.Fatalf("unmarshal verify result: %v", err)
	}
	if !verifyPayload.Valid || verifyPayload.BlindWatermark == nil || !verifyPayload.BlindWatermark.Verified {
		t.Fatalf("expected valid embedded seal + verified watermark, got %+v", verifyPayload)
	}

	// 4. Wire HTTP route smoke check for /render-preset-doc
	httpRes, err := plug.handleWireHTTP(context.Background(), wireclient.HTTPInvokeParams{
		Method: http.MethodPost,
		Path:   "/api/v1/ext/routes/ext-office-tools/render-preset-doc",
		Body:   []byte(`{"preset":"financial_brief","format":"typst","period":"2026 Q4"}`),
	})
	if err != nil || httpRes.StatusCode != http.StatusOK {
		t.Fatalf("Wire HTTP /render-preset-doc failed: status=%d err=%v body=%s", httpRes.StatusCode, err, string(httpRes.Body))
	}
}
