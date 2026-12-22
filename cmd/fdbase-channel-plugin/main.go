package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/realchendahuang/fdbase/server/pkg/extsdk"
)

// SidecarServer serves FDBase Channel Plugin Protocol v1.0 JSON-RPC 2.0 requests over stdio.
type SidecarServer struct {
	adapter     ProviderAdapter
	httpClient  *http.Client
	startedAt   time.Time
	mu          sync.RWMutex
	initialized bool
	stopped     bool
}

// NewSidecarServer constructs a sidecar server bound to the given provider name.
func NewSidecarServer(provider string) (*SidecarServer, error) {
	adapter, err := newProviderAdapter(provider)
	if err != nil {
		return nil, err
	}
	return &SidecarServer{
		adapter:    adapter,
		httpClient: &http.Client{Timeout: 10 * time.Second},
		startedAt:  time.Now().UTC(),
	}, nil
}

// Health returns the current extsdk.HealthStatus-compatible health snapshot.
func (s *SidecarServer) Health() HealthResult {
	s.mu.RLock()
	initialized := s.initialized
	stopped := s.stopped
	s.mu.RUnlock()

	state := "ready"
	healthy := true
	msg := "channel sidecar operational"
	if stopped {
		state = "stopped"
		healthy = false
		msg = "channel sidecar shutting down"
	} else if !initialized {
		msg = "channel sidecar ready (awaiting channel.init)"
	}

	return HealthResult{
		HealthStatus: extsdk.HealthStatus{
			Healthy:   healthy,
			State:     state,
			Message:   msg,
			CheckedAt: time.Now().UTC(),
			Details: map[string]string{
				"provider":         s.adapter.Name(),
				"protocol_version": ProtocolVersion,
				"tier":             s.adapter.Capabilities().Tier,
			},
		},
		Provider:        s.adapter.Name(),
		Version:         Version,
		ProtocolVersion: ProtocolVersion,
		Initialized:     initialized,
		UptimeMS:        time.Since(s.startedAt).Milliseconds(),
	}
}

// HandleRequest executes one JSON-RPC 2.0 request and reports whether the server should exit.
func (s *SidecarServer) HandleRequest(ctx context.Context, req RPCRequest) (RPCResponse, bool) {
	id := req.ID
	if len(id) == 0 {
		id = json.RawMessage("null")
	}

	if req.JSONRPC != "2.0" {
		return RPCResponse{
			JSONRPC: "2.0",
			ID:      id,
			Error: &RPCError{
				Code:    rpcCodeInvalidRequest,
				Message: fmt.Sprintf("invalid jsonrpc version %q (expected \"2.0\")", req.JSONRPC),
			},
		}, false
	}

	switch req.Method {
	case "channel.init":
		var params InitParams
		if len(req.Params) > 0 && string(req.Params) != "null" {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return errorResponse(id, rpcCodeInvalidParams, "invalid channel.init params: "+err.Error()), false
			}
		}
		if params.Provider != "" && !strings.EqualFold(strings.ReplaceAll(params.Provider, "-", "_"), s.adapter.Name()) {
			return errorResponse(id, rpcCodeInvalidParams,
				fmt.Sprintf("provider mismatch: sidecar started for %q, got %q", s.adapter.Name(), params.Provider)), false
		}
		if err := s.adapter.Init(params.Config); err != nil {
			return errorResponse(id, rpcCodeInvalidParams, err.Error()), false
		}
		s.mu.Lock()
		s.initialized = true
		s.mu.Unlock()

		return okResponse(id, InitResult{
			OK:              true,
			Provider:        s.adapter.Name(),
			ProtocolVersion: ProtocolVersion,
			Version:         Version,
			Capabilities:    s.adapter.Capabilities(),
		}), false

	case "channel.health":
		return okResponse(id, s.Health()), false

	case "channel.render_card":
		card, pwaOverride, err := decodeRenderCardParams(req.Params)
		if err != nil {
			return errorResponse(id, rpcCodeInvalidParams, err.Error()), false
		}
		rendered, err := s.adapter.RenderCard(card, pwaOverride)
		if err != nil {
			return errorResponse(id, rpcCodeInvalidParams, err.Error()), false
		}
		return okResponse(id, rendered), false

	case "channel.send":
		var params SendParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return errorResponse(id, rpcCodeInvalidParams, "invalid channel.send params: "+err.Error()), false
		}
		res, err := s.adapter.Send(ctx, s.httpClient, params)
		if err != nil {
			return errorResponse(id, rpcCodeInternalError, err.Error()), false
		}
		return okResponse(id, res), false

	case "channel.parse_webhook":
		var params ParseWebhookParams
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return errorResponse(id, rpcCodeInvalidParams, "invalid channel.parse_webhook params: "+err.Error()), false
		}
		body := []byte(params.Body)
		if len(body) == 0 && params.RawBody != "" {
			body = []byte(params.RawBody)
		} else if len(body) > 0 && body[0] == '"' {
			var asStr string
			if err := json.Unmarshal(body, &asStr); err == nil {
				body = []byte(asStr)
			}
		}
		res, err := s.adapter.ParseWebhook(params.Headers, body)
		if err != nil {
			return errorResponse(id, rpcCodeInvalidParams, err.Error()), false
		}
		return okResponse(id, res), false

	case "channel.shutdown":
		var params ShutdownParams
		if len(req.Params) > 0 && string(req.Params) != "null" {
			_ = json.Unmarshal(req.Params, &params)
		}
		s.mu.Lock()
		s.stopped = true
		s.mu.Unlock()

		return okResponse(id, ShutdownResult{
			OK:       true,
			Provider: s.adapter.Name(),
			State:    "stopped",
			Reason:   params.Reason,
		}), true

	default:
		return errorResponse(id, rpcCodeMethodNotFound, fmt.Sprintf("method %q not found", req.Method)), false
	}
}

func decodeRenderCardParams(raw json.RawMessage) (*extsdk.AbstractCardIR, string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, "", errors.New("channel.render_card requires params with card")
	}
	var wrapped RenderCardParams
	if err := json.Unmarshal(raw, &wrapped); err != nil {
		return nil, "", fmt.Errorf("invalid channel.render_card params: %w", err)
	}
	if wrapped.Card != nil {
		return wrapped.Card, wrapped.PWABaseURL, nil
	}
	// Allow passing AbstractCardIR directly as params for caller convenience.
	var direct extsdk.AbstractCardIR
	if err := json.Unmarshal(raw, &direct); err != nil {
		return nil, "", fmt.Errorf("invalid AbstractCardIR params: %w", err)
	}
	if direct.Title == "" && direct.CardID == "" && direct.FallbackText == "" {
		return nil, "", errors.New("channel.render_card requires a valid card object")
	}
	return &direct, "", nil
}

func okResponse(id json.RawMessage, result any) RPCResponse {
	return RPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Result:  result,
	}
}

func errorResponse(id json.RawMessage, code int, msg string) RPCResponse {
	return RPCResponse{
		JSONRPC: "2.0",
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: msg,
		},
	}
}

// ServeStdio processes newline-delimited JSON-RPC 2.0 requests from r and writes responses to w.
func (s *SidecarServer) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	reader := bufio.NewReaderSize(r, 64*1024)
	writer := bufio.NewWriterSize(w, 64*1024)

	for {
		select {
		case <-ctx.Done():
			return nil
		default:
		}

		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}

		trimmed := strings.TrimSpace(string(line))
		if trimmed != "" {
			var req RPCRequest
			var resp RPCResponse
			var shouldExit bool

			if parseErr := json.Unmarshal([]byte(trimmed), &req); parseErr != nil {
				resp = errorResponse(json.RawMessage("null"), rpcCodeParseError, "invalid JSON: "+parseErr.Error())
			} else {
				resp, shouldExit = s.HandleRequest(ctx, req)
			}

			out, marshalErr := json.Marshal(resp)
			if marshalErr != nil {
				out, _ = json.Marshal(errorResponse(json.RawMessage("null"), rpcCodeInternalError, marshalErr.Error()))
			}
			if _, werr := writer.Write(out); werr != nil {
				return werr
			}
			if werr := writer.WriteByte('\n'); werr != nil {
				return werr
			}
			if werr := writer.Flush(); werr != nil {
				return werr
			}
			if shouldExit {
				return nil
			}
		}

		if errors.Is(err, io.EOF) {
			return nil
		}
	}
}

func (s *SidecarServer) startHealthServer(addr string) (*http.Server, error) {
	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		h := s.Health()
		w.Header().Set("Content-Type", "application/json")
		if !h.Healthy {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		_ = json.NewEncoder(w).Encode(h)
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	go func() {
		_ = srv.Serve(ln)
	}()
	return srv, nil
}

func main() {
	var (
		provider    string
		healthAddr  string
		showVersion bool
	)
	flag.StringVar(&provider, "provider", "", "Channel provider adapter: slack | telegram | dingtalk | wechat_clawbot | discord | whatsapp_cloud | teams")
	flag.StringVar(&healthAddr, "health-addr", "", "Optional HTTP listen address exposing /healthz (e.g. 127.0.0.1:9091)")
	flag.BoolVar(&showVersion, "version", false, "Print version and exit")
	flag.Parse()

	if showVersion {
		fmt.Fprintf(os.Stdout, "fdbase-channel-plugin %s (%s)\n", Version, ProtocolVersion)
		return
	}

	srv, err := NewSidecarServer(provider)
	if err != nil {
		fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: %v\n", err)
		os.Exit(2)
	}

	var httpSrv *http.Server
	if strings.TrimSpace(healthAddr) != "" {
		httpSrv, err = srv.startHealthServer(healthAddr)
		if err != nil {
			fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: start health server: %v\n", err)
			os.Exit(1)
		}
		defer func() {
			shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = httpSrv.Shutdown(shutCtx)
		}()
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "fdbase-channel-plugin: stdio error: %v\n", err)
		os.Exit(1)
	}
}
