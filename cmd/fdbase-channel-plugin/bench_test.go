package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strconv"
	"testing"
	"time"
)

func BenchmarkRenderCard_AllAdapters(b *testing.B) {
	card := sampleApprovalCard("bench123456")
	for _, key := range allAdapterKeys {
		adp, err := newProviderAdapter(key)
		if err != nil {
			b.Fatalf("newProviderAdapter(%s): %v", key, err)
		}
		_ = adp.Init(map[string]any{
			"pwa_base_url":    "https://box.example.com",
			"pwa_sign_secret": "bench-pwa-secret",
		})
		b.Run(key, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				if _, err := adp.RenderCard(card); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkParseWebhook_Slack(b *testing.B) {
	const secret = "bench-slack-signing-secret"
	adp := &slackAdapter{}
	_ = adp.Init(map[string]any{"signing_secret": secret})

	body := []byte(`{"type":"block_actions","event_id":"EvBench1","user":{"id":"U9988","name":"Alice Manager"},"channel":{"id":"C01OPS"},"message":{"ts":"1734400001.000100"},"actions":[{"action_id":"approve","block_id":"apv_bench123","value":"apv:ok:bench123"}]}`)
	ts := strconv.FormatInt(time.Now().UTC().Unix(), 10)
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("v0:" + ts + ":"))
	mac.Write(body)
	headers := map[string]string{
		"X-Slack-Request-Timestamp": ts,
		"X-Slack-Signature":         "v0=" + hex.EncodeToString(mac.Sum(nil)),
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := adp.ParseWebhook(headers, body); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkScrubSecrets_Channel(b *testing.B) {
	secrets := []string{
		"xoxb-1234567890-abcdefghijklm",
		"xapp-1-A0123456789-secretSocketToken",
		"https://hooks.slack.com/services/T000/B000/SECRET",
	}
	b.Run("clean_message", func(b *testing.B) {
		msg := "upstream returned HTTP 503: service temporarily unavailable"
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = scrubSecrets(msg, secrets...)
		}
	})
	b.Run("leaking_secret", func(b *testing.B) {
		msg := "upstream error token=xoxb-1234567890-abcdefghijklm rejected"
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = scrubSecrets(msg, secrets...)
		}
	})
}

func BenchmarkTruncateRunes(b *testing.B) {
	short := "Approve Export Quote Discount"
	long := "Approve Export Quote Discount / 审批外贸报价单超长标题测试数据用于验证零切片分配截断热路径"
	b.Run("fast_no_clip", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = truncateRunes(short, 60)
		}
	})
	b.Run("utf8_clip", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			_ = truncateRunes(long, 20)
		}
	})
}
