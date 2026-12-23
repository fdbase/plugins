package main

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

func TestPluginRuntime_WireV2_ReverseWS_AndLegacyFallback(t *testing.T) {
	t.Run("wire_v2 over /api/v1/ext/wire/ws", func(t *testing.T) {
		var (
			regSeen    atomic.Int32
			healthSeen atomic.Int32
			inboundCh  = make(chan InboundParams, 1)
			outResCh   = make(chan OutboundResult, 1)
			probeCh    = make(chan extsdk.HealthStatus, 1)
		)

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/api/v1/ext/wire/ws" {
				http.Error(w, "wrong path: "+r.URL.Path, http.StatusNotFound)
				return
			}
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()

			ctx := r.Context()
			for {
				_, raw, err := conn.Read(ctx)
				if err != nil {
					return
				}
				var frame RPCFrame
				if err := json.Unmarshal(raw, &frame); err != nil {
					continue
				}
				switch frame.Method {
				case MethodPluginRegister:
					var p RegisterParams
					_ = json.Unmarshal(frame.Params, &p)
					if p.PluginSlug == "channel-slack" && len(p.AdapterCapabilities["slack"]) > 0 {
						regSeen.Add(1)
					}
					ack, _ := json.Marshal(map[string]any{
						"accepted":         true,
						"plugin_slug":      p.PluginSlug,
						"protocol_version": WireProtocolVersion,
					})
					b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
					_ = conn.Write(ctx, websocket.MessageText, b)

					// Probe plugin.health and dispatch channel.outbound from host -> plugin.
					hReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9001`), Method: MethodPluginHealth})
					_ = conn.Write(ctx, websocket.MessageText, hReq)

					outParams, _ := json.Marshal(OutboundParams{
						DeliveryID: "dlv-wire-v2",
						ChannelID:  "channel-slack",
						Target:     "C01WIRE",
						Text:       "hello wire v2",
					})
					oReq, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`9002`), Method: MethodChannelOutbound, Params: outParams})
					_ = conn.Write(ctx, websocket.MessageText, oReq)

				case MethodPluginHealth:
					healthSeen.Add(1)
					ack, _ := json.Marshal(map[string]any{"ok": true, "plugin_slug": "channel-slack"})
					b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
					_ = conn.Write(ctx, websocket.MessageText, b)

				case MethodChannelInbound:
					var p InboundParams
					_ = json.Unmarshal(frame.Params, &p)
					inboundCh <- p
					ack, _ := json.Marshal(map[string]any{"ok": true, "status": "accepted"})
					b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: ack})
					_ = conn.Write(ctx, websocket.MessageText, b)

				case "":
					// Responses to host -> plugin calls.
					switch strings.TrimSpace(string(frame.ID)) {
					case "9001":
						var st extsdk.HealthStatus
						_ = json.Unmarshal(frame.Result, &st)
						probeCh <- st
					case "9002":
						var res OutboundResult
						_ = json.Unmarshal(frame.Result, &res)
						outResCh <- res
					}
				}
			}
		}))
		defer srv.Close()

		rt, err := NewPluginRuntime(RuntimeConfig{
			ServerURL:    srv.URL,
			Protocol:     "wire_v2",
			Token:        "tok-v2",
			Adapter:      "slack",
			DryRun:       true,
			PingInterval: 40 * time.Millisecond,
			RPCTimeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewPluginRuntime: %v", err)
		}
		if !strings.Contains(rt.WSEndpoint(), "/api/v1/ext/wire/ws") {
			t.Fatalf("expected wire v2 endpoint, got %q", rt.WSEndpoint())
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- rt.Run(ctx) }()

		waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
		defer waitCancel()
		if err := rt.WaitConnected(waitCtx); err != nil {
			t.Fatalf("WaitConnected: %v", err)
		}

		select {
		case st := <-probeCh:
			if !st.Healthy || st.State != "ready" {
				t.Fatalf("unexpected plugin.health response: %+v", st)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for plugin.health response")
		}

		select {
		case out := <-outResCh:
			if !out.OK || !out.DryRun || out.Adapter != "slack" {
				t.Fatalf("unexpected channel.outbound response: %+v", out)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for channel.outbound response")
		}

		if _, err := rt.SendInbound(waitCtx, InboundParams{
			ChannelID:        "channel-slack",
			ExternalThreadID: "C01WIRE",
			ExternalUserID:   "U42",
			Text:             "inbound over wire v2",
		}); err != nil {
			t.Fatalf("SendInbound: %v", err)
		}
		select {
		case in := <-inboundCh:
			if in.Text != "inbound over wire v2" {
				t.Fatalf("unexpected inbound text: %+v", in)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for channel.inbound")
		}

		// Wait for at least one plugin.health heartbeat.
		deadline := time.Now().Add(2 * time.Second)
		for healthSeen.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if regSeen.Load() != 1 || healthSeen.Load() == 0 {
			t.Fatalf("expected regSeen=1 healthSeen>=1, got reg=%d health=%d", regSeen.Load(), healthSeen.Load())
		}

		cancel()
		<-done
	})

	t.Run("wire_v2 auto-fallback to legacy channel.register host", func(t *testing.T) {
		var legacyReg atomic.Int32
		var legacyPing atomic.Int32

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
			if err != nil {
				return
			}
			defer func() { _ = conn.CloseNow() }()

			ctx := r.Context()
			for {
				_, raw, err := conn.Read(ctx)
				if err != nil {
					return
				}
				var frame RPCFrame
				if err := json.Unmarshal(raw, &frame); err != nil {
					continue
				}
				switch frame.Method {
				case MethodPluginRegister:
					b, _ := json.Marshal(RPCFrame{
						JSONRPC: JSONRPCVersion,
						ID:      frame.ID,
						Error:   &RPCError{Code: rpcCodeMethodNotFound, Message: "method not found"},
					})
					_ = conn.Write(ctx, websocket.MessageText, b)
				case MethodChannelRegister:
					legacyReg.Add(1)
					b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: json.RawMessage(`{"ok":true,"slug":"channel-telegram"}`)})
					_ = conn.Write(ctx, websocket.MessageText, b)
				case MethodChannelPing:
					legacyPing.Add(1)
					b, _ := json.Marshal(RPCFrame{JSONRPC: JSONRPCVersion, ID: frame.ID, Result: json.RawMessage(`{"pong":true,"ts":1}`)})
					_ = conn.Write(ctx, websocket.MessageText, b)
				}
			}
		}))
		defer srv.Close()

		rt, err := NewPluginRuntime(RuntimeConfig{
			ServerURL:    srv.URL + "/api/v1/ext/channels/channel-telegram/ws",
			Protocol:     "wire_v2",
			Adapter:      "telegram",
			DryRun:       true,
			PingInterval: 35 * time.Millisecond,
			RPCTimeout:   2 * time.Second,
		})
		if err != nil {
			t.Fatalf("NewPluginRuntime: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- rt.Run(ctx) }()

		waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
		defer waitCancel()
		if err := rt.WaitConnected(waitCtx); err != nil {
			t.Fatalf("WaitConnected failed on legacy fallback: %v", err)
		}

		deadline := time.Now().Add(2 * time.Second)
		for legacyPing.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if legacyReg.Load() != 1 || legacyPing.Load() == 0 {
			t.Fatalf("expected legacy fallback reg=1 ping>=1, got reg=%d ping=%d", legacyReg.Load(), legacyPing.Load())
		}

		cancel()
		<-done
	})
}

func TestPluginRuntime_WireV2_UDS(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "fdbch-")
	if err != nil {
		t.Fatalf("mkdirtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "w.sock")

	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer func() { _ = ln.Close() }()

	outResCh := make(chan OutboundResult, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		rd := bufio.NewReader(conn)
		wr := bufio.NewWriter(conn)
		writeUDS := func(f RPCFrame) {
			raw, _ := json.Marshal(f)
			var hdr [4]byte
			binary.BigEndian.PutUint32(hdr[:], uint32(len(raw)))
			_, _ = wr.Write(hdr[:])
			_, _ = wr.Write(raw)
			_ = wr.Flush()
		}
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(rd, hdr[:]); err != nil {
				return
			}
			buf := make([]byte, binary.BigEndian.Uint32(hdr[:]))
			if _, err := io.ReadFull(rd, buf); err != nil {
				return
			}
			var f RPCFrame
			if json.Unmarshal(buf, &f) != nil {
				continue
			}
			switch f.Method {
			case MethodPluginRegister:
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"accepted":true,"plugin_slug":"channel-discord","protocol_version":"fdbase.wire/v2"}`)})
				params, _ := json.Marshal(OutboundParams{DeliveryID: "uds-1", ChannelID: "channel-discord", Target: "ch-1", Text: "hello over uds"})
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: json.RawMessage(`77`), Method: MethodChannelOutbound, Params: params})
			case MethodPluginHealth:
				writeUDS(RPCFrame{JSONRPC: JSONRPCVersion, ID: f.ID, Result: json.RawMessage(`{"ok":true}`)})
			case "":
				if strings.TrimSpace(string(f.ID)) == "77" {
					var res OutboundResult
					_ = json.Unmarshal(f.Result, &res)
					outResCh <- res
				}
			}
		}
	}()

	rt, err := NewPluginRuntime(RuntimeConfig{
		UDSSocket:    sock,
		Adapter:      "discord",
		DryRun:       true,
		PingInterval: 100 * time.Millisecond,
		RPCTimeout:   2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewPluginRuntime UDS: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- rt.Run(ctx) }()

	waitCtx, waitCancel := context.WithTimeout(ctx, 3*time.Second)
	defer waitCancel()
	if err := rt.WaitConnected(waitCtx); err != nil {
		t.Fatalf("WaitConnected UDS: %v", err)
	}

	select {
	case res := <-outResCh:
		if !res.OK || res.Adapter != "discord" || !res.DryRun {
			t.Fatalf("unexpected UDS outbound result: %+v", res)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for UDS outbound response")
	}

	cancel()
	<-done
}
