package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

type rpcClient struct {
	t      *testing.T
	cmd    *exec.Cmd
	stdin  io.WriteCloser
	stdout *bufio.Reader
	nextID int
}

func startSidecarSubprocess(t *testing.T, binPath, provider string) *rpcClient {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	t.Cleanup(cancel)

	cmd := exec.CommandContext(ctx, binPath, "--provider", provider)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatalf("stdin pipe: %v", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	var stderrBuf strings.Builder
	cmd.Stderr = &stderrBuf

	if err := cmd.Start(); err != nil {
		t.Fatalf("start sidecar (%s): %v", provider, err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			_ = stdin.Close()
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
		if stderrBuf.Len() > 0 && t.Failed() {
			t.Logf("sidecar (%s) stderr:\n%s", provider, stderrBuf.String())
		}
	})

	return &rpcClient{
		t:      t,
		cmd:    cmd,
		stdin:  stdin,
		stdout: bufio.NewReader(stdout),
	}
}

type rawRPCResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

func (c *rpcClient) call(method string, params any) rawRPCResponse {
	c.t.Helper()
	c.nextID++
	req := map[string]any{
		"jsonrpc": "2.0",
		"id":      c.nextID,
		"method":  method,
		"params":  params,
	}
	raw, err := json.Marshal(req)
	if err != nil {
		c.t.Fatalf("marshal rpc request %s: %v", method, err)
	}
	if _, err := c.stdin.Write(append(raw, '\n')); err != nil {
		c.t.Fatalf("write rpc request %s: %v", method, err)
	}

	line, err := c.stdout.ReadBytes('\n')
	if err != nil {
		c.t.Fatalf("read rpc response %s: %v", method, err)
	}
	var resp rawRPCResponse
	if err := json.Unmarshal(line, &resp); err != nil {
		c.t.Fatalf("unmarshal rpc response %s (%q): %v", method, string(line), err)
	}
	if resp.JSONRPC != "2.0" {
		c.t.Fatalf("expected jsonrpc=2.0, got %q", resp.JSONRPC)
	}
	return resp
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
		FallbackText: "Approve quote discount? Reply /批准 " + shortID,
		FallbackURL:  "https://box.example.com/approvals/" + shortID,
	}
}

func buildSidecarBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fdbase-channel-plugin")
	buildCmd := exec.Command("go", "build", "-o", binPath, ".")
	out, err := buildCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go build fdbase-channel-plugin failed: %v\n%s", err, string(out))
	}
	return binPath
}

func TestSidecarSubprocess_AllSevenProvidersLifecycle(t *testing.T) {
	binPath := buildSidecarBinary(t)
	const shortID = "9f8e7d6c5b4a"
	card := sampleApprovalCard(shortID)

	type providerCase struct {
		provider             string
		expectedTier         string
		expectedDialect      string
		initConfig           func(mockURL string) map[string]any
		threadKey            string
		verifyNativeCard     func(t *testing.T, rendered RenderCardResult)
		cardActionWebhook    json.RawMessage
		badTokenWebhook      json.RawMessage
		inboundWebhook       json.RawMessage
		expectActionToken    string
		expectActionDec      string
		expectInboundText    string
	}

	cases := []providerCase{
		{
			provider:        "slack",
			expectedTier:    tierNativeCard,
			expectedDialect: "slack_block_kit",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":      "xoxb-test-token",
					"signing_secret": "slack-test-secret",
					"webhook_url":    mockURL,
					"pwa_base_url":   "https://box.example.com",
				}
			},
			threadKey: "C01SALESOPS",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					Text   string           `json:"text"`
					Blocks []map[string]any `json:"blocks"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("slack native payload invalid JSON: %v", err)
				}
				if payload.Text == "" || len(payload.Blocks) < 4 {
					t.Fatalf("expected slack Block Kit header/section/actions/context, got %d blocks", len(payload.Blocks))
				}
				if payload.Blocks[0]["type"] != "header" {
					t.Fatalf("expected first block type=header, got %v", payload.Blocks[0]["type"])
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
			expectActionToken: "apv:ok:" + shortID,
			expectActionDec:   "approved",
			expectInboundText: "Please quote CIF Hamburg",
		},
		{
			provider:        "telegram",
			expectedTier:    tierInlineButtons,
			expectedDialect: "telegram_inline_keyboard",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":    "123456:TEST_BOT_TOKEN",
					"api_base_url": mockURL,
					"parse_mode":   "Markdown",
				}
			},
			threadKey: "-1001999888",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					Text        string `json:"text"`
					ReplyMarkup struct {
						InlineKeyboard [][]map[string]string `json:"inline_keyboard"`
					} `json:"reply_markup"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("telegram native payload invalid JSON: %v", err)
				}
				if len(payload.ReplyMarkup.InlineKeyboard) < 1 || len(payload.ReplyMarkup.InlineKeyboard[0]) != 2 {
					t.Fatalf("expected 2 inline keyboard buttons, got %+v", payload.ReplyMarkup.InlineKeyboard)
				}
				for _, btn := range payload.ReplyMarkup.InlineKeyboard[0] {
					if len(btn["callback_data"]) == 0 || len(btn["callback_data"]) > extsdk.MaxCallbackTokenBytes {
						t.Fatalf("invalid telegram callback_data %q", btn["callback_data"])
					}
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
			expectActionToken: "apv:no:" + shortID,
			expectActionDec:   "rejected",
			expectInboundText: "Send updated packing list",
		},
		{
			provider:        "dingtalk",
			expectedTier:    tierNativeCard,
			expectedDialect: "dingtalk_action_card",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"app_key":           "ding_app_key",
					"app_secret":        "ding_app_secret",
					"robot_webhook_url": mockURL + "/robot/send",
					"robot_sign_secret": "SEC_dingtalk_test_secret",
					"pwa_base_url":      "https://box.example.com",
				}
			},
			threadKey: "cid_sales_room_01",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					MsgType    string `json:"msgtype"`
					ActionCard struct {
						Title string              `json:"title"`
						Text  string              `json:"text"`
						Btns  []map[string]string `json:"btns"`
					} `json:"actionCard"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("dingtalk native payload invalid JSON: %v", err)
				}
				if payload.MsgType != "actionCard" {
					t.Fatalf("expected msgtype=actionCard, got %q", payload.MsgType)
				}
				if len(payload.ActionCard.Btns) != 2 {
					t.Fatalf("expected 2 ActionCard buttons, got %d", len(payload.ActionCard.Btns))
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"msgId": "dt_msg_001",
				"outTrackId": "apv_9f8e7d6c5b4a",
				"userId": "staff_007",
				"senderNick": "王经理",
				"conversationId": "cid_sales_room_01",
				"content": {
					"cardPrivateData": {
						"params": {
							"action_id": "approve",
							"callback_token": "apv:ok:9f8e7d6c5b4a"
						}
					}
				}
			}`),
			inboundWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msgId": "dt_msg_002",
				"conversationId": "cid_sales_room_01",
				"senderStaffId": "staff_008",
				"senderNick": "李业务",
				"text": {"content": "请核对德国客户 HS 编码"}
			}`),
			expectActionToken: "apv:ok:" + shortID,
			expectActionDec:   "approved",
			expectInboundText: "请核对德国客户 HS 编码",
		},
		{
			provider:        "wechat_clawbot",
			expectedTier:    tierPlaintextCommand,
			expectedDialect: "wechat_clawbot_1v1",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"clawbot_app_id":    "clawbot_official_001",
					"clawbot_api_token": "clawbot_bearer_secret",
					"pwa_sign_secret":   "pwa_hmac_secret_123456",
					"pwa_base_url":      "https://box.example.com",
					"api_endpoint":      mockURL + "/clawbot/send",
				}
			},
			threadKey: "wx_openid_boss_01",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				if len(rendered.Commands) != 2 || rendered.Commands[0] != "/批准 "+shortID || rendered.Commands[1] != "/驳回 "+shortID {
					t.Fatalf("unexpected clawbot commands: %+v", rendered.Commands)
				}
				if !strings.Contains(rendered.SignedPWAURL, "sig=") || !strings.Contains(rendered.SignedPWAURL, "exp=") || !strings.Contains(rendered.SignedPWAURL, "aid="+shortID) {
					t.Fatalf("expected signed mobile PWA link, got %q", rendered.SignedPWAURL)
				}
				var payload struct {
					MsgType     string `json:"msgtype"`
					ClawbotCard struct {
						Mode           string `json:"mode"`
						UnofficialHook bool   `json:"unofficial_hook"`
					} `json:"clawbot_card"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("clawbot native payload invalid JSON: %v", err)
				}
				if payload.MsgType != "text" || payload.ClawbotCard.Mode != "official_1v1" || payload.ClawbotCard.UnofficialHook {
					t.Fatalf("expected official 1v1 compliant clawbot card, got %+v", payload)
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msg_id": "cb_msg_001",
				"session_id": "wx_openid_boss_01",
				"from_user": "wx_openid_boss_01",
				"sender_name": "陈总",
				"content": "/批准 9f8e7d6c5b4a 同意特批发货"
			}`),
			inboundWebhook: json.RawMessage(`{
				"msgtype": "text",
				"msg_id": "cb_msg_002",
				"session_id": "wx_openid_boss_01",
				"from_user": "wx_openid_boss_01",
				"sender_name": "陈总",
				"content": "汇总本周待审批报价单"
			}`),
			expectActionToken: "apv:ok:" + shortID,
			expectActionDec:   "approved",
			expectInboundText: "汇总本周待审批报价单",
		},
		{
			provider:        "discord",
			expectedTier:    tierNativeCard,
			expectedDialect: "discord_embed_components",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"bot_token":          "discord-test-bot-token",
					"public_key":         "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
					"api_base_url":       mockURL + "/api/v10",
					"default_channel_id": "123456789012345678",
					"pwa_base_url":       "https://box.example.com",
				}
			},
			threadKey: "123456789012345678",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					Content string `json:"content"`
					Embeds  []struct {
						Title       string              `json:"title"`
						Description string              `json:"description"`
						Fields      []map[string]any    `json:"fields"`
					} `json:"embeds"`
					Components []struct {
						Type       int              `json:"type"`
						Components []map[string]any `json:"components"`
					} `json:"components"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("discord native payload invalid JSON: %v", err)
				}
				if len(payload.Embeds) != 1 || payload.Embeds[0].Title == "" || len(payload.Embeds[0].Fields) < 3 {
					t.Fatalf("expected Discord Embed with title and fields, got %+v", payload.Embeds)
				}
				if len(payload.Components) < 1 || payload.Components[0].Type != 1 || len(payload.Components[0].Components) != 2 {
					t.Fatalf("expected Discord ActionRow with 2 buttons, got %+v", payload.Components)
				}
				for _, btn := range payload.Components[0].Components {
					cid, _ := btn["custom_id"].(string)
					if len(cid) == 0 || len(cid) > extsdk.MaxCallbackTokenBytes {
						t.Fatalf("invalid discord custom_id %q", cid)
					}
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
				"message": {"id": "msg_556677"},
				"data": {"component_type": 2, "custom_id": "apv:ok:this_token_is_way_longer_than_32_bytes"}
			}`),
			inboundWebhook: json.RawMessage(`{
				"t": "MESSAGE_CREATE",
				"d": {
					"id": "msg_556678",
					"channel_id": "123456789012345678",
					"content": "Check Hamburg container schedule",
					"author": {"id": "77889901", "username": "dave_logistics", "global_name": "Dave Logistics"}
				}
			}`),
			expectActionToken: "apv:ok:" + shortID,
			expectActionDec:   "approved",
			expectInboundText: "Check Hamburg container schedule",
		},
		{
			provider:        "whatsapp_cloud",
			expectedTier:    tierInlineButtons,
			expectedDialect: "whatsapp_interactive_buttons",
			initConfig: func(mockURL string) map[string]any {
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
			threadKey: "8613800138000",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					MessagingProduct string `json:"messaging_product"`
					Type             string `json:"type"`
					Interactive      struct {
						Type   string `json:"type"`
						Action struct {
							Buttons []struct {
								Type  string `json:"type"`
								Reply struct {
									ID    string `json:"id"`
									Title string `json:"title"`
								} `json:"reply"`
							} `json:"buttons"`
						} `json:"action"`
					} `json:"interactive"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("whatsapp_cloud native payload invalid JSON: %v", err)
				}
				if payload.MessagingProduct != "whatsapp" || payload.Type != "interactive" || payload.Interactive.Type != "button" {
					t.Fatalf("unexpected whatsapp interactive payload: %+v", payload)
				}
				if len(payload.Interactive.Action.Buttons) != 2 {
					t.Fatalf("expected 2 WhatsApp Interactive Reply Buttons, got %d", len(payload.Interactive.Action.Buttons))
				}
				for _, btn := range payload.Interactive.Action.Buttons {
					if len(btn.Reply.ID) == 0 || len(btn.Reply.ID) > extsdk.MaxCallbackTokenBytes {
						t.Fatalf("invalid whatsapp button reply.id %q", btn.Reply.ID)
					}
					if len([]rune(btn.Reply.Title)) > 20 {
						t.Fatalf("whatsapp button title exceeds 20 chars: %q", btn.Reply.Title)
					}
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{
					"id": "WABA_001",
					"changes": [{
						"field": "messages",
						"value": {
							"contacts": [{"wa_id": "8613800138000", "profile": {"name": "Emma Export"}}],
							"messages": [{
								"from": "8613800138000",
								"id": "wamid.HBgMODYxMzgwMDEzODAwMA==",
								"timestamp": "1734400200",
								"type": "interactive",
								"interactive": {
									"type": "button_reply",
									"button_reply": {"id": "apv:no:9f8e7d6c5b4a", "title": "Reject / 驳回"}
								}
							}]
						}
					}]
				}]
			}`),
			badTokenWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{
					"id": "WABA_001",
					"changes": [{
						"field": "messages",
						"value": {
							"messages": [{
								"from": "8613800138000",
								"id": "wamid.BADTOKEN",
								"timestamp": "1734400201",
								"type": "interactive",
								"interactive": {
									"type": "button_reply",
									"button_reply": {"id": "apv:no:12345678901234567890123456789012345", "title": "Reject"}
								}
							}]
						}
					}]
				}]
			}`),
			inboundWebhook: json.RawMessage(`{
				"object": "whatsapp_business_account",
				"entry": [{
					"id": "WABA_001",
					"changes": [{
						"field": "messages",
						"value": {
							"contacts": [{"wa_id": "8613800138000", "profile": {"name": "Emma Export"}}],
							"messages": [{
								"from": "8613800138000",
								"id": "wamid.TEXT002",
								"timestamp": "1734400205",
								"type": "text",
								"text": {"body": "Confirm FOB Shenzhen invoice"}
							}]
						}
					}]
				}]
			}`),
			expectActionToken: "apv:no:" + shortID,
			expectActionDec:   "rejected",
			expectInboundText: "Confirm FOB Shenzhen invoice",
		},
		{
			provider:        "teams",
			expectedTier:    tierNativeCard,
			expectedDialect: "teams_adaptive_card_1_5",
			initConfig: func(mockURL string) map[string]any {
				return map[string]any{
					"app_id":                  "00000000-1111-2222-3333-444444444444",
					"app_password":            "teams-bot-client-secret",
					"tenant_id":               "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
					"service_url":             mockURL,
					"default_conversation_id": "19:sales-ops@thread.tacv2",
					"pwa_base_url":            "https://box.example.com",
				}
			},
			threadKey: "19:sales-ops@thread.tacv2",
			verifyNativeCard: func(t *testing.T, rendered RenderCardResult) {
				var payload struct {
					Type        string `json:"type"`
					Attachments []struct {
						ContentType string `json:"contentType"`
						Content     struct {
							Type    string           `json:"type"`
							Version string           `json:"version"`
							Body    []map[string]any `json:"body"`
							Actions []struct {
								Type  string         `json:"type"`
								Title string         `json:"title"`
								Data  map[string]any `json:"data"`
							} `json:"actions"`
						} `json:"content"`
					} `json:"attachments"`
				}
				if err := json.Unmarshal(rendered.NativePayload, &payload); err != nil {
					t.Fatalf("teams native payload invalid JSON: %v", err)
				}
				if payload.Type != "message" || len(payload.Attachments) != 1 {
					t.Fatalf("expected Teams Bot Framework message with 1 attachment, got %+v", payload)
				}
				cardContent := payload.Attachments[0].Content
				if payload.Attachments[0].ContentType != "application/vnd.microsoft.card.adaptive" || cardContent.Type != "AdaptiveCard" || cardContent.Version != "1.5" {
					t.Fatalf("expected Adaptive Card 1.5 attachment, got %+v", payload.Attachments[0])
				}
				submitCount := 0
				for _, act := range cardContent.Actions {
					if act.Type == "Action.Submit" {
						submitCount++
						tok, _ := act.Data["callback_token"].(string)
						if len(tok) == 0 || len(tok) > extsdk.MaxCallbackTokenBytes {
							t.Fatalf("invalid teams Action.Submit callback_token %q", tok)
						}
					}
				}
				if submitCount != 2 {
					t.Fatalf("expected 2 Teams Action.Submit buttons, got %d", submitCount)
				}
			},
			cardActionWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_act_001",
				"replyToId": "teams_card_001",
				"from": {"id": "29:user-01", "aadObjectId": "aad-mgr-001", "name": "Frank Finance"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"value": {
					"action_id": "approve",
					"card_id": "apv_9f8e7d6c5b4a",
					"callback_token": "apv:ok:9f8e7d6c5b4a"
				}
			}`),
			badTokenWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_act_002",
				"replyToId": "teams_card_001",
				"from": {"id": "29:user-01", "aadObjectId": "aad-mgr-001", "name": "Frank Finance"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"value": {
					"action_id": "approve",
					"callback_token": "apv:ok:exceeds_thirty_two_byte_hard_protocol_limit"
				}
			}`),
			inboundWebhook: json.RawMessage(`{
				"type": "message",
				"id": "teams_msg_002",
				"from": {"id": "29:user-02", "aadObjectId": "aad-sales-002", "name": "Grace Sales"},
				"conversation": {"id": "19:sales-ops@thread.tacv2"},
				"text": "<at>FDBase Bot</at> Prepare quarterly CRM forecast"
			}`),
			expectActionToken: "apv:ok:" + shortID,
			expectActionDec:   "approved",
			expectInboundText: "Prepare quarterly CRM forecast",
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.provider, func(t *testing.T) {
			var (
				mu           sync.Mutex
				receivedHits int
				lastPath     string
			)
			mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				receivedHits++
				lastPath = r.URL.RequestURI()
				mu.Unlock()
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ok":true,"id":"ext_msg_999","ts":"1734400999.000001","result":{"message_id":999},"messages":[{"id":"wamid.mock.999"}]}`))
			}))
			defer mockServer.Close()

			cli := startSidecarSubprocess(t, binPath, tc.provider)

			// 1. channel.init
			initResp := cli.call("channel.init", InitParams{
				Provider: tc.provider,
				Config:   tc.initConfig(mockServer.URL),
			})
			if initResp.Error != nil {
				t.Fatalf("channel.init failed: %+v", initResp.Error)
			}
			var initRes InitResult
			if err := json.Unmarshal(initResp.Result, &initRes); err != nil {
				t.Fatalf("decode init result: %v", err)
			}
			if !initRes.OK || initRes.Provider != tc.provider || initRes.ProtocolVersion != ProtocolVersion {
				t.Fatalf("unexpected init result: %+v", initRes)
			}
			if initRes.Capabilities.MaxCallbackTokenBytes != extsdk.MaxCallbackTokenBytes || initRes.Capabilities.Unofficial {
				t.Fatalf("unexpected capabilities: %+v", initRes.Capabilities)
			}

			// 2. channel.health
			healthResp := cli.call("channel.health", map[string]any{})
			if healthResp.Error != nil {
				t.Fatalf("channel.health failed: %+v", healthResp.Error)
			}
			var healthRes HealthResult
			if err := json.Unmarshal(healthResp.Result, &healthRes); err != nil {
				t.Fatalf("decode health result: %v", err)
			}
			if !healthRes.Healthy || healthRes.State != "ready" || !healthRes.Initialized || healthRes.Version != Version {
				t.Fatalf("unexpected health result: %+v", healthRes)
			}

			// 3. channel.render_card
			renderResp := cli.call("channel.render_card", RenderCardParams{Card: card})
			if renderResp.Error != nil {
				t.Fatalf("channel.render_card failed: %+v", renderResp.Error)
			}
			var renderRes RenderCardResult
			if err := json.Unmarshal(renderResp.Result, &renderRes); err != nil {
				t.Fatalf("decode render_card result: %v", err)
			}
			if renderRes.Tier != tc.expectedTier || renderRes.Dialect != tc.expectedDialect {
				t.Fatalf("expected tier=%s dialect=%s, got tier=%s dialect=%s",
					tc.expectedTier, tc.expectedDialect, renderRes.Tier, renderRes.Dialect)
			}
			if renderRes.MaxCallbackTokenBytes != extsdk.MaxCallbackTokenBytes {
				t.Fatalf("expected max_callback_token_bytes=32, got %d", renderRes.MaxCallbackTokenBytes)
			}
			tc.verifyNativeCard(t, renderRes)

			// 3b. Strict >32B callback_token MUST be rejected!
			badCard := sampleApprovalCard(shortID)
			badCard.Actions[0].CallbackToken = strings.Repeat("a", 33)
			badRender := cli.call("channel.render_card", RenderCardParams{Card: badCard})
			if badRender.Error == nil || badRender.Error.Code != rpcCodeInvalidParams {
				t.Fatalf("expected invalid params error for 33-byte callback_token, got %+v", badRender)
			}

			// 4a. channel.send (dry_run=true)
			dryTrue := true
			drySendResp := cli.call("channel.send", SendParams{
				ThreadKey: tc.threadKey,
				Card:      card,
				DryRun:    &dryTrue,
			})
			if drySendResp.Error != nil {
				t.Fatalf("channel.send dry_run failed: %+v", drySendResp.Error)
			}
			var drySendRes SendResult
			if err := json.Unmarshal(drySendResp.Result, &drySendRes); err != nil {
				t.Fatalf("decode dry_run send result: %v", err)
			}
			if !drySendRes.OK || !drySendRes.DryRun || drySendRes.ExternalMessageID == "" {
				t.Fatalf("unexpected dry_run send result: %+v", drySendRes)
			}

			// 4b. channel.send (live HTTP POST against httptest mock server)
			dryFalse := false
			liveSendResp := cli.call("channel.send", SendParams{
				ThreadKey: tc.threadKey,
				Card:      card,
				DryRun:    &dryFalse,
			})
			if liveSendResp.Error != nil {
				t.Fatalf("channel.send live HTTP failed: %+v", liveSendResp.Error)
			}
			var liveSendRes SendResult
			if err := json.Unmarshal(liveSendResp.Result, &liveSendRes); err != nil {
				t.Fatalf("decode live send result: %v", err)
			}
			if !liveSendRes.OK || liveSendRes.DryRun || liveSendRes.HTTPStatus != http.StatusOK {
				t.Fatalf("unexpected live send result: %+v", liveSendRes)
			}
			mu.Lock()
			hits := receivedHits
			pathSeen := lastPath
			mu.Unlock()
			if hits != 1 {
				t.Fatalf("expected 1 upstream HTTP delivery, got %d (path=%q)", hits, pathSeen)
			}

			// 5a. channel.parse_webhook (card_action)
			actionResp := cli.call("channel.parse_webhook", ParseWebhookParams{
				Body: tc.cardActionWebhook,
			})
			if actionResp.Error != nil {
				t.Fatalf("channel.parse_webhook card_action failed: %+v", actionResp.Error)
			}
			var actionRes ParseWebhookResult
			if err := json.Unmarshal(actionResp.Result, &actionRes); err != nil {
				t.Fatalf("decode parse_webhook card_action: %v", err)
			}
			if actionRes.EventType != "card_action" || actionRes.CardAction == nil {
				t.Fatalf("expected card_action result, got %+v", actionRes)
			}
			if actionRes.CardAction.CallbackToken != tc.expectActionToken {
				t.Fatalf("expected callback_token=%q, got %q", tc.expectActionToken, actionRes.CardAction.CallbackToken)
			}
			if len(actionRes.CardAction.CallbackToken) > extsdk.MaxCallbackTokenBytes {
				t.Fatalf("parsed callback_token exceeds 32 bytes: %q", actionRes.CardAction.CallbackToken)
			}
			if actionRes.CardAction.Decision != tc.expectActionDec {
				t.Fatalf("expected decision=%q, got %q", tc.expectActionDec, actionRes.CardAction.Decision)
			}

			// 5a-2. Inbound callback with >32B callback_token MUST be rejected when provided.
			if len(tc.badTokenWebhook) > 0 {
				badWebhookResp := cli.call("channel.parse_webhook", ParseWebhookParams{
					Body: tc.badTokenWebhook,
				})
				if badWebhookResp.Error == nil || badWebhookResp.Error.Code != rpcCodeInvalidParams {
					t.Fatalf("expected invalid params error for >32B inbound callback_token, got %+v", badWebhookResp)
				}
			}

			// 5b. channel.parse_webhook (inbound_message)
			inboundResp := cli.call("channel.parse_webhook", ParseWebhookParams{
				Body: tc.inboundWebhook,
			})
			if inboundResp.Error != nil {
				t.Fatalf("channel.parse_webhook inbound_message failed: %+v", inboundResp.Error)
			}
			var inboundRes ParseWebhookResult
			if err := json.Unmarshal(inboundResp.Result, &inboundRes); err != nil {
				t.Fatalf("decode parse_webhook inbound_message: %v", err)
			}
			if inboundRes.EventType != "inbound_message" || inboundRes.InboundMessage == nil {
				t.Fatalf("expected inbound_message result, got %+v", inboundRes)
			}
			if inboundRes.InboundMessage.SourceDriver != tc.provider || inboundRes.InboundMessage.ContentMarkdown != tc.expectInboundText {
				t.Fatalf("unexpected inbound message: %+v", inboundRes.InboundMessage)
			}

			// 6. channel.shutdown -> graceful process exit (code 0)
			shutResp := cli.call("channel.shutdown", ShutdownParams{Reason: "test complete"})
			if shutResp.Error != nil {
				t.Fatalf("channel.shutdown failed: %+v", shutResp.Error)
			}
			var shutRes ShutdownResult
			if err := json.Unmarshal(shutResp.Result, &shutRes); err != nil {
				t.Fatalf("decode shutdown result: %v", err)
			}
			if !shutRes.OK || shutRes.State != "stopped" {
				t.Fatalf("unexpected shutdown result: %+v", shutRes)
			}
			if err := cli.cmd.Wait(); err != nil {
				t.Fatalf("expected clean exit code 0 after channel.shutdown, got: %v", err)
			}
		})
	}
}
