package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

// mockControlPlane simulates the FDBase control plane GET /api/v1/ext/channels/{slug}/ws
// Reverse WebSocket endpoint using standard JSON-RPC 2.0 over github.com/coder/websocket.
type mockControlPlane struct {
	t           *testing.T
	srv         *httptest.Server
	expectSlug  string
	expectToken string

	mu           sync.Mutex
	activeConn   *websocket.Conn
	pending      map[string]chan RPCFrame
	reqSeq       atomic.Int64
	connCount    atomic.Int32
	pingCount    atomic.Int32
	registerCh   chan RegisterParams
	inboundCh    chan InboundParams
	pingCh       chan PingParams
	dropFirstOne atomic.Bool
}

func newMockControlPlane(t *testing.T, expectSlug, expectToken string) *mockControlPlane {
	t.Helper()
	cp := &mockControlPlane{
		t:           t,
		expectSlug:  expectSlug,
		expectToken: expectToken,
		pending:     make(map[string]chan RPCFrame),
		registerCh:  make(chan RegisterParams, 8),
		inboundCh:   make(chan InboundParams, 32),
		pingCh:      make(chan PingParams, 16),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/ext/channels/", cp.handleWS)
	cp.srv = httptest.NewServer(mux)
	t.Cleanup(cp.srv.Close)
	return cp
}

func (cp *mockControlPlane) handleWS(w http.ResponseWriter, r *http.Request) {
	// Verify endpoint path: /api/v1/ext/channels/{slug}/ws
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/v1/ext/channels/")
	if !strings.HasSuffix(trimmed, "/ws") {
		http.Error(w, "invalid ws path", http.StatusNotFound)
		return
	}
	slug := strings.TrimSuffix(trimmed, "/ws")
	if cp.expectSlug != "" && slug != cp.expectSlug {
		http.Error(w, fmt.Sprintf("unexpected slug %q (want %q)", slug, cp.expectSlug), http.StatusBadRequest)
		return
	}

	// Verify auth token via X-FDBase-Plugin-Token or Authorization: Bearer <token>.
	if cp.expectToken != "" {
		hdrTok := strings.TrimSpace(r.Header.Get(HeaderPluginToken))
		bearer := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
		if hdrTok != cp.expectToken && bearer != cp.expectToken {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(defaultReadLimitBytes)

	connNum := cp.connCount.Add(1)
	cp.mu.Lock()
	cp.activeConn = conn
	cp.mu.Unlock()
	defer func() {
		cp.mu.Lock()
		if cp.activeConn == conn {
			cp.activeConn = nil
		}
		for k, ch := range cp.pending {
			close(ch)
			delete(cp.pending, k)
		}
		cp.mu.Unlock()
	}()

	ctx := r.Context()
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var frame RPCFrame
		if err := json.Unmarshal(data, &frame); err != nil {
			continue
		}

		hasMethod := strings.TrimSpace(frame.Method) != ""
		hasID := len(frame.ID) > 0 && string(frame.ID) != "null"

		// Response to a control-plane -> plugin call (channel.outbound / channel.health).
		if !hasMethod && hasID {
			key := canonicalRPCID(frame.ID)
			cp.mu.Lock()
			ch, ok := cp.pending[key]
			if ok {
				delete(cp.pending, key)
			}
			cp.mu.Unlock()
			if ok {
				ch <- frame
				close(ch)
			}
			continue
		}

		// Plugin -> control-plane request.
		switch frame.Method {
		case MethodChannelRegister:
			var params RegisterParams
			if err := json.Unmarshal(frame.Params, &params); err != nil {
				cp.writeFrame(ctx, conn, RPCFrame{
					JSONRPC: JSONRPCVersion,
					ID:      frame.ID,
					Error:   &RPCError{Code: rpcCodeInvalidParams, Message: err.Error()},
				})
				continue
			}
			resRaw, _ := json.Marshal(map[string]any{"ok": true, "slug": params.Slug})
			cp.writeFrame(ctx, conn, RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Result:  resRaw,
			})
			cp.registerCh <- params

			// If configured to drop the first connection to test reconnect backoff.
			if connNum == 1 && cp.dropFirstOne.Load() {
				_ = conn.Close(websocket.StatusGoingAway, "simulated network drop")
				return
			}

		case MethodChannelPing:
			var params PingParams
			_ = json.Unmarshal(frame.Params, &params)
			cp.pingCount.Add(1)
			select {
			case cp.pingCh <- params:
			default:
			}
			resRaw, _ := json.Marshal(PongResult{Pong: true, TS: params.TS})
			cp.writeFrame(ctx, conn, RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Result:  resRaw,
			})

		case MethodChannelInbound:
			var params InboundParams
			if err := json.Unmarshal(frame.Params, &params); err != nil {
				cp.writeFrame(ctx, conn, RPCFrame{
					JSONRPC: JSONRPCVersion,
					ID:      frame.ID,
					Error:   &RPCError{Code: rpcCodeInvalidParams, Message: err.Error()},
				})
				continue
			}
			cp.inboundCh <- params
			resRaw, _ := json.Marshal(map[string]any{"ok": true, "accepted": true})
			cp.writeFrame(ctx, conn, RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Result:  resRaw,
			})

		default:
			cp.writeFrame(ctx, conn, RPCFrame{
				JSONRPC: JSONRPCVersion,
				ID:      frame.ID,
				Error:   &RPCError{Code: rpcCodeMethodNotFound, Message: "unknown method " + frame.Method},
			})
		}
	}
}

func (cp *mockControlPlane) writeFrame(ctx context.Context, conn *websocket.Conn, frame RPCFrame) {
	raw, err := json.Marshal(frame)
	if err != nil {
		return
	}
	wctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	_ = conn.Write(wctx, websocket.MessageText, raw)
}

func (cp *mockControlPlane) callPlugin(ctx context.Context, method string, params any) (RPCFrame, error) {
	cp.mu.Lock()
	conn := cp.activeConn
	if conn == nil {
		cp.mu.Unlock()
		return RPCFrame{}, fmt.Errorf("no active plugin ws connection")
	}
	idNum := cp.reqSeq.Add(1)
	idStr := fmt.Sprintf("cp-%d", idNum)
	idRaw, _ := json.Marshal(idStr)
	key := "s:" + idStr
	respCh := make(chan RPCFrame, 1)
	cp.pending[key] = respCh
	cp.mu.Unlock()

	paramsRaw, err := json.Marshal(params)
	if err != nil {
		return RPCFrame{}, err
	}
	cp.writeFrame(ctx, conn, RPCFrame{
		JSONRPC: JSONRPCVersion,
		ID:      idRaw,
		Method:  method,
		Params:  paramsRaw,
	})

	select {
	case resp, ok := <-respCh:
		if !ok {
			return RPCFrame{}, fmt.Errorf("connection closed waiting for %s response", method)
		}
		return resp, nil
	case <-ctx.Done():
		return RPCFrame{}, ctx.Err()
	}
}

func sampleApprovalCard(shortID string) *extsdk.AbstractCardIR {
	return &extsdk.AbstractCardIR{
		CardID:  "apv_" + shortID,
		Title:   "Approve Export Quote Discount / 审批外贸折扣",
		Summary: "Order #QT-2026-088 margin dropped to 12.1% (floor 15%).",
		Sections: []extsdk.CardSection{
			{
				Heading: "Quotation Context",
				Fields: map[string]string{
					"buyer":    "Nordic Industrial GmbH",
					"incoterm": "CIF Hamburg",
					"margin":   "12.1%",
				},
			},
		},
		Actions: []extsdk.CardAction{
			{
				ID:            "approve",
				Label:         "Approve / 批准",
				Style:         "primary",
				CallbackToken: "apv:ok:" + shortID,
			},
			{
				ID:            "reject",
				Label:         "Reject / 驳回",
				Style:         "danger",
				CallbackToken: "apv:no:" + shortID,
			},
		},
		FallbackText: "Approve quote discount? Reply /批准 " + shortID + " or /驳回 " + shortID,
		FallbackURL:  "https://box.example.com/approvals/" + shortID + "?exp=1999999999&sig=0123456789abcdef",
	}
}

func postSignedModeBWebhook(t *testing.T, urlStr, secret string, body []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, urlStr, bytes.NewReader(body))
	if err != nil {
		t.Fatalf("new webhook request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if secret != "" {
		ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
		req.Header.Set(HeaderFDBaseTimestamp, ts)
		req.Header.Set(HeaderFDBaseSignature, SignModeBWebhook(secret, ts, body))
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post webhook %s: %v", urlStr, err)
	}
	return resp
}

func TestReverseWS_AllSevenAdapters_FullRoundTrip(t *testing.T) {
	const (
		shortID       = "9f8e7d6c5b4a"
		pluginToken   = "fdb_plug_test_secret_token"
		webhookSecret = "fdb_mode_b_hmac_secret_123"
	)
	card := sampleApprovalCard(shortID)

	type adapterCase struct {
		adapter           string
		expectedSlug      string
		expectedTier      string
		expectedDialect   string
		adapterConfig     func(mockURL string) map[string]any
		target            string
		verifyPayload     func(t *testing.T, raw []byte)
		cardActionWebhook json.RawMessage
		badTokenWebhook   json.RawMessage
		inboundWebhook    json.RawMessage
		expectActionText  string
		expectInboundText string
	}

	cases := []adapterCase{
		{
			adapter:         "dingtalk",
			expectedSlug:    "channel-dingtalk",
			expectedTier:    tierNativeCard,
			expectedDialect: "dingtalk_action_card",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"app_key":           "ding_app_key",
					"app_secret":        "ding_app_secret",
					"robot_webhook_url": mockURL + "/robot/send",
					"robot_sign_secret": "SEC_dingtalk_test_secret",
					"pwa_base_url":      "https://box.example.com",
				}
			},
			target: "cid_sales_room_01",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					MsgType    string `json:"msgtype"`
					ActionCard struct {
						Title string              `json:"title"`
						Btns  []map[string]string `json:"btns"`
					} `json:"actionCard"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.MsgType != "actionCard" || len(p.ActionCard.Btns) != 2 {
					t.Fatalf("invalid dingtalk outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"msgId": "dt_msg_001",
				"outTrackId": "apv_9f8e7d6c5b4a",
				"userId": "staff_007",
				"senderNick": "王经理",
				"conversationId": "cid_sales_room_01",
				"content": {"cardPrivateData": {"params": {"action_id": "approve", "callback_token": "apv:ok:9f8e7d6c5b4a"}}}
			}`),
			inboundWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msgId": "dt_msg_002",
				"conversationId": "cid_sales_room_01",
				"senderStaffId": "staff_008",
				"senderNick": "李业务",
				"text": {"content": "请核对德国客户 HS 编码"}
			}`),
			expectActionText:  "apv:ok:" + shortID,
			expectInboundText: "请核对德国客户 HS 编码",
		},
		{
			adapter:         "discord",
			expectedSlug:    "channel-discord",
			expectedTier:    tierNativeCard,
			expectedDialect: "discord_embed_components",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":          "discord-test-bot-token",
					"public_key":         "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					"api_base_url":       mockURL + "/api/v10",
					"default_channel_id": "123456789012345678",
					"pwa_base_url":       "https://box.example.com",
				}
			},
			target: "123456789012345678",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					Embeds     []map[string]any `json:"embeds"`
					Components []map[string]any `json:"components"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || len(p.Embeds) != 1 || len(p.Components) < 1 {
					t.Fatalf("invalid discord outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"type": 3,
				"id": "inter_90001",
				"channel_id": "123456789012345678",
				"member": {"user": {"id": "77889900", "username": "alice_ops", "global_name": "Alice Ops"}},
				"message": {"id": "msg_556677"},
				"data": {"component_type": 2, "custom_id": "apv:ok:9f8e7d6c5b4a"}
			}`),
			badTokenWebhook: json.RawMessage(`{
				"type": 3,
				"id": "inter_90002",
				"channel_id": "123456789012345678",
				"member": {"user": {"id": "77889900", "username": "alice_ops"}},
				"data": {"component_type": 2, "custom_id": "apv:ok:this_token_is_way_longer_than_32_bytes"}
			}`),
			inboundWebhook: json.RawMessage(`{
				"t": "MESSAGE_CREATE",
				"d": {"id": "msg_556678", "channel_id": "123456789012345678", "content": "Check Hamburg container schedule", "author": {"id": "77889901", "username": "dave_logistics", "global_name": "Dave Logistics"}}
			}`),
			expectActionText:  "apv:ok:" + shortID,
			expectInboundText: "Check Hamburg container schedule",
		},
		{
			adapter:         "slack",
			expectedSlug:    "channel-slack",
			expectedTier:    tierNativeCard,
			expectedDialect: "slack_block_kit",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":      "xoxb-test-token",
					"signing_secret": "slack-test-secret",
					"webhook_url":    mockURL,
					"pwa_base_url":   "https://box.example.com",
				}
			},
			target: "C01SALESOPS",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					Text   string           `json:"text"`
					Blocks []map[string]any `json:"blocks"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.Text == "" || len(p.Blocks) < 4 {
					t.Fatalf("invalid slack outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"type": "block_actions",
				"event_id": "EvSlack001",
				"user": {"id": "U9988", "name": "Alice Manager"},
				"channel": {"id": "C01SALESOPS"},
				"message": {"ts": "1734400001.000100"},
				"actions": [{"action_id": "approve", "block_id": "apv_9f8e7d6c5b4a", "value": "apv:ok:9f8e7d6c5b4a"}]
			}`),
			inboundWebhook: json.RawMessage(`{
				"type": "event_callback",
				"event_id": "EvSlack002",
				"event": {"type": "message", "user": "U1122", "channel": "C01SALESOPS", "text": "Please quote CIF Hamburg", "ts": "1734400002.000200"}
			}`),
			expectActionText:  "apv:ok:" + shortID,
			expectInboundText: "Please quote CIF Hamburg",
		},
		{
			adapter:         "teams",
			expectedSlug:    "channel-teams",
			expectedTier:    tierNativeCard,
			expectedDialect: "teams_adaptive_card_1_5",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"app_id":                  "00000000-1111-2222-3333-444444444444",
					"app_password":            "teams-bot-client-secret",
					"tenant_id":               "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
					"token_url":               mockURL + "/oauth2/v2.0/token",
					"service_url":             mockURL,
					"default_conversation_id": "19:sales-ops@thread.tacv2",
					"pwa_base_url":            "https://box.example.com",
				}
			},
			target: "19:sales-ops@thread.tacv2",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					Type        string `json:"type"`
					Attachments []struct {
						ContentType string `json:"contentType"`
					} `json:"attachments"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.Type != "message" || len(p.Attachments) != 1 || p.Attachments[0].ContentType != "application/vnd.microsoft.card.adaptive" {
					t.Fatalf("invalid teams outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_act_001",
				"replyToId": "teams_card_001",
				"from": {"id": "29:user-01", "aadObjectId": "aad-mgr-001", "name": "Frank Finance"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"value": {"action_id": "approve", "card_id": "apv_9f8e7d6c5b4a", "callback_token": "apv:ok:9f8e7d6c5b4a"}
			}`),
			badTokenWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_act_002",
				"from": {"id": "29:user-01", "name": "Frank Finance"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"value": {"action_id": "approve", "callback_token": "apv:ok:exceeds_thirty_two_byte_hard_protocol_limit"}
			}`),
			inboundWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_msg_002",
				"from": {"id": "29:user-02", "aadObjectId": "aad-sales-002", "name": "Grace Sales"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"text": "<at>FDBase Bot</at> Prepare quarterly CRM forecast"
			}`),
			expectActionText:  "apv:ok:" + shortID,
			expectInboundText: "Prepare quarterly CRM forecast",
		},
		{
			adapter:         "telegram",
			expectedSlug:    "channel-telegram",
			expectedTier:    tierInlineButtons,
			expectedDialect: "telegram_inline_keyboard",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":    "123456:TEST_BOT_TOKEN",
					"api_base_url": mockURL,
					"parse_mode":   "Markdown",
				}
			},
			target: "-1001999888",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					Text        string `json:"text"`
					ReplyMarkup struct {
						InlineKeyboard [][]map[string]string `json:"inline_keyboard"`
					} `json:"reply_markup"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || len(p.ReplyMarkup.InlineKeyboard) < 1 || len(p.ReplyMarkup.InlineKeyboard[0]) != 2 {
					t.Fatalf("invalid telegram outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"update_id": 1001,
				"callback_query": {
					"id": "cbq_7788",
					"data": "apv:no:9f8e7d6c5b4a",
					"from": {"id": 42001, "username": "bob_director"},
					"message": {"message_id": 88, "chat": {"id": -1001999888}}
				}
			}`),
			inboundWebhook: json.RawMessage(`{
				"update_id": 1002,
				"message": {
					"message_id": 89,
					"date": 1734400100,
					"text": "Send updated packing list",
					"from": {"id": 42002, "first_name": "Claire"},
					"chat": {"id": -1001999888}
				}
			}`),
			expectActionText:  "apv:no:" + shortID,
			expectInboundText: "Send updated packing list",
		},
		{
			adapter:         "wechat-clawbot",
			expectedSlug:    "channel-wechat-clawbot",
			expectedTier:    tierPlaintextCommand,
			expectedDialect: "wechat_clawbot_1v1",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"clawbot_app_id":    "clawbot_official_001",
					"clawbot_api_token": "clawbot_bearer_secret",
					"pwa_base_url":      "https://box.example.com",
					"api_endpoint":      mockURL + "/clawbot/send",
				}
			},
			target: "wx_openid_boss_01",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					MsgType     string `json:"msgtype"`
					ClawbotCard struct {
						Mode           string `json:"mode"`
						UnofficialHook bool   `json:"unofficial_hook"`
					} `json:"clawbot_card"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.MsgType != "text" || p.ClawbotCard.Mode != "official_1v1" || p.ClawbotCard.UnofficialHook {
					t.Fatalf("invalid wechat-clawbot outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msg_id": "cb_msg_001",
				"session_id": "wx_openid_boss_01",
				"from_user": "wx_openid_boss_01",
				"sender_name": "陈总",
				"callback_token": "apv:ok:9f8e7d6c5b4a",
				"card_id": "apv_9f8e7d6c5b4a",
				"action_id": "approve"
			}`),
			inboundWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msg_id": "cb_msg_002",
				"session_id": "wx_openid_boss_01",
				"from_user": "wx_openid_boss_01",
				"sender_name": "陈总",
				"content": "汇总本周待审批报价单"
			}`),
			expectActionText:  "apv:ok:" + shortID,
			expectInboundText: "汇总本周待审批报价单",
		},
		{
			adapter:         "whatsapp-cloud",
			expectedSlug:    "channel-whatsapp-cloud",
			expectedTier:    tierInlineButtons,
			expectedDialect: "whatsapp_interactive_buttons",
			adapterConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"access_token":      "EAAG-test-whatsapp-token",
					"app_secret":        "wa-meta-app-secret",
					"verify_token":      "wa-verify-secret",
					"phone_number_id":   "109876543210",
					"api_base_url":      mockURL + "/v21.0",
					"default_recipient": "8613800138000",
					"pwa_base_url":      "https://box.example.com",
				}
			},
			target: "8613800138000",
			verifyPayload: func(t *testing.T, raw []byte) {
				var p struct {
					MessagingProduct string `json:"messaging_product"`
					Type             string `json:"type"`
					Interactive      struct {
						Type string `json:"type"`
					} `json:"interactive"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.MessagingProduct != "whatsapp" || p.Type != "interactive" || p.Interactive.Type != "button" {
					t.Fatalf("invalid whatsapp-cloud outbound payload: err=%v body=%s", err, string(raw))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{"id": "WABA_001", "changes": [{"field": "messages", "value": {
					"contacts": [{"wa_id": "8613800138000", "profile": {"name": "Emma Export"}}],
					"messages": [{"from": "8613800138000", "id": "wamid.123", "timestamp": "1734400200", "type": "interactive", "interactive": {"type": "button_reply", "button_reply": {"id": "apv:no:9f8e7d6c5b4a", "title": "Reject"}}}]
				}}]}]
			}`),
			badTokenWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{"id": "WABA_001", "changes": [{"field": "messages", "value": {
					"messages": [{"from": "8613800138000", "id": "wamid.BAD", "type": "interactive", "interactive": {"type": "button_reply", "button_reply": {"id": "apv:no:12345678901234567890123456789012345", "title": "Reject"}}}]
				}}]}]
			}`),
			inboundWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{"id": "WABA_001", "changes": [{"field": "messages", "value": {
					"contacts": [{"wa_id": "8613800138000", "profile": {"name": "Emma Export"}}],
					"messages": [{"from": "8613800138000", "id": "wamid.TEXT002", "timestamp": "1734400205", "type": "text", "text": {"body": "Confirm FOB Shenzhen invoice"}}]
				}}]}]
			}`),
			expectActionText:  "apv:no:" + shortID,
			expectInboundText: "Confirm FOB Shenzhen invoice",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.adapter, func(t *testing.T) {
			// Upstream IM API mock server.
			var (
				upstreamMu   sync.Mutex
				upstreamBody []byte
				upstreamHits int
			)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				if strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token") {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"token_type":"Bearer","expires_in":3600,"access_token":"mock-entra-access-token"}`))
					return
				}
				upstreamMu.Lock()
				upstreamHits++
				upstreamBody = b
				upstreamMu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"id":"ext_msg_999","ts":"1734400999.000001","result":{"message_id":999},"messages":[{"id":"wamid.mock.999"}]}`))
			}))
			defer upstream.Close()

			cp := newMockControlPlane(t, tc.expectedSlug, pluginToken)

			rt, err := NewPluginRuntime(RuntimeConfig{
				ServerURL:     cp.srv.URL,
				Token:         pluginToken,
				Adapter:       tc.adapter,
				WebhookListen: "127.0.0.1:0",
				WebhookSecret: webhookSecret,
				AdapterConfigs: map[string]map[string]any{
					tc.adapter: tc.adapterConfig(upstream.URL),
				},
				PingInterval:   80 * time.Millisecond,
				InitialBackoff: 30 * time.Millisecond,
				MaxBackoff:     100 * time.Millisecond,
			})
			if err != nil {
				t.Fatalf("NewPluginRuntime(%s): %v", tc.adapter, err)
			}

			runCtx, cancel := context.WithCancel(context.Background())
			runErrCh := make(chan error, 1)
			go func() {
				runErrCh <- rt.Run(runCtx)
				close(runErrCh)
			}()
			t.Cleanup(func() {
				cancel()
				<-runErrCh
			})

			// 1. Verify channel.register handshake.
			select {
			case reg := <-cp.registerCh:
				if reg.Slug != tc.expectedSlug {
					t.Fatalf("register slug=%q, want %q", reg.Slug, tc.expectedSlug)
				}
				if reg.Version != Version {
					t.Fatalf("register version=%q, want %q", reg.Version, Version)
				}
				if len(reg.Adapters) != 1 || reg.Adapters[0] != tc.adapter {
					t.Fatalf("register adapters=%v, want [%s]", reg.Adapters, tc.adapter)
				}
				if len(reg.Capabilities) == 0 {
					t.Fatalf("register capabilities empty")
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("timed out waiting for channel.register")
			}

			if err := rt.WaitConnected(runCtx); err != nil {
				t.Fatalf("WaitConnected: %v", err)
			}

			// 2. Verify channel.ping heartbeat.
			select {
			case ping := <-cp.pingCh:
				if ping.TS <= 0 {
					t.Fatalf("expected positive ping ts, got %d", ping.TS)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for channel.ping heartbeat")
			}

			// 3. Verify channel.health probe from control plane.
			healthFrame, err := cp.callPlugin(runCtx, MethodChannelHealth, map[string]any{})
			if err != nil {
				t.Fatalf("call channel.health: %v", err)
			}
			if healthFrame.Error != nil {
				t.Fatalf("channel.health error: %+v", healthFrame.Error)
			}
			var health HealthResult
			if err := json.Unmarshal(healthFrame.Result, &health); err != nil {
				t.Fatalf("unmarshal health: %v", err)
			}
			if !health.OK || health.Slug != tc.expectedSlug || health.Version != Version {
				t.Fatalf("unexpected channel.health result: %+v", health)
			}

			// 3b. Verify HTTP /healthz endpoint on webhook listener.
			hzResp, err := http.Get("http://" + rt.WebhookAddr() + "/healthz")
			if err != nil {
				t.Fatalf("GET /healthz: %v", err)
			}
			_, _ = io.Copy(io.Discard, hzResp.Body)
			hzResp.Body.Close()
			if hzResp.StatusCode != http.StatusOK {
				t.Fatalf("GET /healthz status=%d, want 200", hzResp.StatusCode)
			}

			// 4a. Verify channel.outbound with AbstractCardIR delivers native card to upstream mock IM server.
			outFrame, err := cp.callPlugin(runCtx, MethodChannelOutbound, OutboundParams{
				DeliveryID: "dlv_" + tc.adapter + "_001",
				ChannelID:  tc.adapter,
				Target:     tc.target,
				Card:       card,
				ReplyTo:    "parent_msg_001",
			})
			if err != nil {
				t.Fatalf("call channel.outbound (card): %v", err)
			}
			if outFrame.Error != nil {
				t.Fatalf("channel.outbound (card) error: %+v", outFrame.Error)
			}
			var outRes OutboundResult
			if err := json.Unmarshal(outFrame.Result, &outRes); err != nil {
				t.Fatalf("unmarshal outbound result: %v", err)
			}
			if !outRes.OK || outRes.ExternalMessageID == "" || outRes.Rendered == nil {
				t.Fatalf("unexpected outbound result: %+v", outRes)
			}
			if outRes.Rendered.Tier != tc.expectedTier || outRes.Rendered.Dialect != tc.expectedDialect {
				t.Fatalf("rendered tier/dialect=%s/%s, want %s/%s",
					outRes.Rendered.Tier, outRes.Rendered.Dialect, tc.expectedTier, tc.expectedDialect)
			}
			upstreamMu.Lock()
			hits := upstreamHits
			bodyCopy := append([]byte(nil), upstreamBody...)
			upstreamMu.Unlock()
			if hits != 1 {
				t.Fatalf("expected 1 upstream HTTP call, got %d", hits)
			}
			tc.verifyPayload(t, bodyCopy)

			// 4b. Verify channel.outbound rejects >32B callback_token with JSON-RPC -32602.
			badCard := sampleApprovalCard(shortID)
			badCard.Actions[0].CallbackToken = strings.Repeat("x", extsdk.MaxCallbackTokenBytes+1)
			badOutFrame, err := cp.callPlugin(runCtx, MethodChannelOutbound, OutboundParams{
				DeliveryID: "dlv_bad",
				ChannelID:  tc.adapter,
				Target:     tc.target,
				Card:       badCard,
			})
			if err != nil {
				t.Fatalf("call channel.outbound (bad token): %v", err)
			}
			if badOutFrame.Error == nil || badOutFrame.Error.Code != rpcCodeInvalidParams {
				t.Fatalf("expected JSON-RPC -32602 for >32B callback_token, got %+v", badOutFrame)
			}

			// 4c. Verify channel.outbound plain text message.
			textFrame, err := cp.callPlugin(runCtx, MethodChannelOutbound, OutboundParams{
				DeliveryID: "dlv_" + tc.adapter + "_002",
				ChannelID:  tc.adapter,
				Target:     tc.target,
				Text:       "Plain outbound notification for " + tc.adapter,
			})
			if err != nil || textFrame.Error != nil {
				t.Fatalf("channel.outbound (text) failed: err=%v rpcErr=%+v", err, textFrame.Error)
			}

			// 5a. Verify channel.inbound via Mode B HMAC-signed webhook (card action).
			whURL := "http://" + rt.WebhookAddr() + "/webhook/" + tc.adapter
			resp := postSignedModeBWebhook(t, whURL, webhookSecret, tc.cardActionWebhook)
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("POST card action webhook status=%d, want 200", resp.StatusCode)
			}
			select {
			case in := <-cp.inboundCh:
				if in.ChannelID != tc.adapter || in.Text != tc.expectActionText || in.ExternalThreadID == "" || in.ExternalUserID == "" {
					t.Fatalf("unexpected inbound card_action: %+v", in)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for channel.inbound (card_action)")
			}

			// 5b. Verify >32B inbound callback token is rejected with 400 Bad Request.
			if len(tc.badTokenWebhook) > 0 {
				badResp := postSignedModeBWebhook(t, whURL, webhookSecret, tc.badTokenWebhook)
				_, _ = io.Copy(io.Discard, badResp.Body)
				badResp.Body.Close()
				if badResp.StatusCode != http.StatusBadRequest {
					t.Fatalf("expected 400 for >32B inbound callback token, got %d", badResp.StatusCode)
				}
			}

			// 5c. Verify channel.inbound via Mode B HMAC-signed webhook (text message).
			resp2 := postSignedModeBWebhook(t, whURL, webhookSecret, tc.inboundWebhook)
			_, _ = io.Copy(io.Discard, resp2.Body)
			resp2.Body.Close()
			if resp2.StatusCode != http.StatusOK {
				t.Fatalf("POST inbound text webhook status=%d, want 200", resp2.StatusCode)
			}
			select {
			case in := <-cp.inboundCh:
				if in.ChannelID != tc.adapter || in.Text != tc.expectInboundText {
					t.Fatalf("unexpected inbound text message: %+v", in)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for channel.inbound (text)")
			}

			// 6. Graceful shutdown.
			cancel()
			select {
			case err := <-runErrCh:
				if err != nil {
					t.Fatalf("Run returned non-nil error on graceful shutdown: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("timed out waiting for graceful shutdown")
			}
		})
	}
}

func TestReverseWS_AllAdaptersMode_Routing(t *testing.T) {
	cp := newMockControlPlane(t, "channel-all", "tok_all_7")

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:      cp.srv.URL,
		Token:          "tok_all_7",
		Adapter:        "all",
		DryRun:         true,
		PingInterval:   5 * time.Second,
		InitialBackoff: 30 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime(all): %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case reg := <-cp.registerCh:
		if reg.Slug != "channel-all" || len(reg.Adapters) != 7 {
			t.Fatalf("unexpected all-mode registration: %+v", reg)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for all-mode channel.register")
	}

	// Route channel.outbound to every single one of the 7 official adapters over 1 WS tunnel.
	for _, adp := range allAdapterKeys {
		frame, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
			DeliveryID: "dlv_all_" + adp,
			ChannelID:  adp,
			Target:     "room_01",
			Text:       "hello " + adp,
		})
		if err != nil || frame.Error != nil {
			t.Fatalf("all-mode outbound to %s failed: err=%v rpcErr=%+v", adp, err, frame.Error)
		}
		var res OutboundResult
		if err := json.Unmarshal(frame.Result, &res); err != nil {
			t.Fatalf("unmarshal outbound result for %s: %v", adp, err)
		}
		if !res.OK || !res.DryRun || res.Adapter != adp || res.ExternalMessageID == "" {
			t.Fatalf("unexpected all-mode result for %s: %+v", adp, res)
		}
	}

	// Unknown channel_id in all-mode must return JSON-RPC -32602.
	badFrame, err := cp.callPlugin(ctx, MethodChannelOutbound, OutboundParams{
		ChannelID: "nonexistent-im",
		Target:    "room_01",
		Text:      "hello",
	})
	if err != nil {
		t.Fatalf("call unknown adapter: %v", err)
	}
	if badFrame.Error == nil || badFrame.Error.Code != rpcCodeInvalidParams {
		t.Fatalf("expected -32602 for unknown adapter, got %+v", badFrame)
	}
}

func TestReverseWS_ReconnectWithExponentialBackoff(t *testing.T) {
	cp := newMockControlPlane(t, "channel-slack", "tok_reconn")
	cp.dropFirstOne.Store(true)

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:      cp.srv.URL,
		Token:          "tok_reconn",
		Adapter:        "slack",
		DryRun:         true,
		PingInterval:   5 * time.Second,
		InitialBackoff: 40 * time.Millisecond,
		MaxBackoff:     160 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	// Connection #1 registers and gets dropped immediately by mock control plane.
	select {
	case <-cp.registerCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for initial channel.register")
	}

	// Connection #2 must automatically reconnect and re-register.
	select {
	case reg2 := <-cp.registerCh:
		if reg2.Slug != "channel-slack" {
			t.Fatalf("reconnect register slug=%q", reg2.Slug)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for reconnected channel.register")
	}

	if got := cp.connCount.Load(); got < 2 {
		t.Fatalf("expected at least 2 ws connections, got %d", got)
	}

	// Verify channel.health works cleanly on the reconnected session.
	healthFrame, err := cp.callPlugin(ctx, MethodChannelHealth, map[string]any{})
	if err != nil || healthFrame.Error != nil {
		t.Fatalf("channel.health after reconnect failed: err=%v rpcErr=%+v", err, healthFrame.Error)
	}
}

func TestModeBHMACVerification(t *testing.T) {
	const secret = "super-secret-mode-b-key"
	cp := newMockControlPlane(t, "channel-slack", "tok_hmac")

	rt, err := NewPluginRuntime(RuntimeConfig{
		ServerURL:     cp.srv.URL,
		Token:         "tok_hmac",
		Adapter:       "slack",
		WebhookListen: "127.0.0.1:0",
		WebhookSecret: secret,
		DryRun:        true,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	select {
	case <-cp.registerCh:
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for register")
	}
	if err := rt.WaitConnected(ctx); err != nil {
		t.Fatalf("WaitConnected: %v", err)
	}

	whURL := "http://" + rt.WebhookAddr() + "/webhook/slack"
	body := []byte(`{"type":"event_callback","event_id":"EvHmac1","event":{"type":"message","user":"U1","channel":"C1","text":"HMAC ok","ts":"1"}}`)

	// 1. Missing headers -> 401
	resp := postSignedModeBWebhook(t, whURL, "", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("missing HMAC headers: got %d, want 401", resp.StatusCode)
	}

	// 2. Wrong secret -> 401
	resp = postSignedModeBWebhook(t, whURL, "wrong-secret", body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("wrong HMAC secret: got %d, want 401", resp.StatusCode)
	}

	// 3. Stale timestamp (>300s skew) -> 401
	staleTS := strconv.FormatInt(time.Now().UTC().Add(-10*time.Minute).Unix(), 10)
	staleReq, _ := http.NewRequest(http.MethodPost, whURL, bytes.NewReader(body))
	staleReq.Header.Set(HeaderFDBaseTimestamp, staleTS)
	staleReq.Header.Set(HeaderFDBaseSignature, SignModeBWebhook(secret, staleTS, body))
	staleResp, err := http.DefaultClient.Do(staleReq)
	if err != nil {
		t.Fatalf("stale webhook request: %v", err)
	}
	staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("stale timestamp: got %d, want 401", staleResp.StatusCode)
	}

	// 4. Valid Mode B HMAC -> 200 OK & delivered over Reverse WS
	validResp := postSignedModeBWebhook(t, whURL, secret, body)
	validResp.Body.Close()
	if validResp.StatusCode != http.StatusOK {
		t.Fatalf("valid HMAC: got %d, want 200", validResp.StatusCode)
	}
	select {
	case in := <-cp.inboundCh:
		if in.Text != "HMAC ok" {
			t.Fatalf("unexpected inbound text %q", in.Text)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for inbound after valid HMAC")
	}
}

func TestCLIVersionFlagAndLdflags(t *testing.T) {
	binPath := filepath.Join(t.TempDir(), "fdbase-channel-plugin")
	build := exec.Command("go", "build", "-ldflags", "-X main.Version=0.3.0-test", "-o", binPath, ".")
	build.Env = append(build.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("go build failed: %v\n%s", err, string(out))
	}

	out, err := exec.Command(binPath, "--version").CombinedOutput()
	if err != nil {
		t.Fatalf("--version failed: %v\n%s", err, string(out))
	}
	got := strings.TrimSpace(string(out))
	if got != "fdbase-channel-plugin 0.3.0-test" {
		t.Fatalf("--version output = %q, want %q", got, "fdbase-channel-plugin 0.3.0-test")
	}
}
