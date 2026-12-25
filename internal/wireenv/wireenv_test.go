package wireenv

import (
	"flag"
	"io"
	"testing"
)

func mapGetenv(m map[string]string) func(string) string {
	return func(k string) string {
		if m == nil {
			return ""
		}
		return m[k]
	}
}

func TestResolve_SupervisorWireURLAutoDetectsReverseWS(t *testing.T) {
	tests := []struct {
		name             string
		env              map[string]string
		args             []string
		defaultTransport string
		want             Config
	}{
		{
			name: "supervisor injects FDBASE_WIRE_URL ws:// with unix_socket fallback",
			env: map[string]string{
				EnvWireURL: "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				SocketPath: "",
			},
		},
		{
			name: "supervisor injects FDBASE_WIRE_URL wss://",
			env: map[string]string{
				EnvWireURL: "wss://control.example.com/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "wss://control.example.com/api/v1/ext/wire/ws",
				SocketPath: "",
			},
		},
		{
			name: "FDBASE_WIRE_URL takes precedence over legacy FDBASE_WIRE_ENDPOINT",
			env: map[string]string{
				EnvWireURL:      "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				EnvWireEndpoint: "ws://127.0.0.1:9999/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				SocketPath: "",
			},
		},
		{
			name: "legacy FDBASE_WIRE_ENDPOINT fallback works and auto-detects reverse_ws",
			env: map[string]string{
				EnvWireEndpoint: "ws://127.0.0.1:9090/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "ws://127.0.0.1:9090/api/v1/ext/wire/ws",
				SocketPath: "",
			},
		},
		{
			name: "https endpoint auto-detects streamable_http",
			env: map[string]string{
				EnvWireURL: "https://control.example.com/api/v1/ext/wire/http",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportStreamableHTTP,
				Endpoint:   "https://control.example.com/api/v1/ext/wire/http",
				SocketPath: "",
			},
		},
		{
			name: "explicit FDBASE_WIRE_SOCKET preserves unix_socket backwards compat",
			env: map[string]string{
				EnvWireSocket: "/var/run/fdbase/wire.sock",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportUnixSocket,
				Endpoint:   DefaultEndpoint,
				SocketPath: "/var/run/fdbase/wire.sock",
			},
		},
		{
			name: "explicit FDBASE_WIRE_SOCKET with FDBASE_WIRE_URL prefers unix_socket unless transport overridden",
			env: map[string]string{
				EnvWireSocket: "/var/run/fdbase/wire.sock",
				EnvWireURL:    "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportReverseWS,
			want: Config{
				Transport:  TransportUnixSocket,
				Endpoint:   "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				SocketPath: "/var/run/fdbase/wire.sock",
			},
		},
		{
			name: "explicit FDBASE_WIRE_TRANSPORT overrides auto-detection",
			env: map[string]string{
				EnvWireTransport: TransportReverseWS,
				EnvWireSocket:    "/var/run/fdbase/wire.sock",
				EnvWireURL:       "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
			},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				SocketPath: "/var/run/fdbase/wire.sock",
			},
		},
		{
			name: "explicit FDBASE_WIRE_TRANSPORT unix_socket preserved",
			env: map[string]string{
				EnvWireTransport: TransportUnixSocket,
				EnvWireSocket:    "/tmp/ext.sock",
			},
			defaultTransport: TransportReverseWS,
			want: Config{
				Transport:  TransportUnixSocket,
				Endpoint:   DefaultEndpoint,
				SocketPath: "/tmp/ext.sock",
			},
		},
		{
			name: "CLI -transport overrides FDBASE_WIRE_TRANSPORT",
			env: map[string]string{
				EnvWireTransport: TransportReverseWS,
				EnvWireURL:       "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
			},
			args:             []string{"-transport", TransportStreamableHTTP, "-endpoint", "http://127.0.0.1:18765/api/v1/ext/wire/http"},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportStreamableHTTP,
				Endpoint:   "http://127.0.0.1:18765/api/v1/ext/wire/http",
				SocketPath: "",
			},
		},
		{
			name: "CLI -socket overrides env URL and selects unix_socket",
			env: map[string]string{
				EnvWireURL: "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
			},
			args:             []string{"-socket", "/tmp/cli.sock"},
			defaultTransport: TransportReverseWS,
			want: Config{
				Transport:  TransportUnixSocket,
				Endpoint:   "ws://127.0.0.1:18765/api/v1/ext/wire/ws",
				SocketPath: "/tmp/cli.sock",
			},
		},
		{
			name: "CLI -endpoint overrides FDBASE_WIRE_SOCKET auto-detection",
			env: map[string]string{
				EnvWireSocket: "/var/run/fdbase/wire.sock",
			},
			args:             []string{"-endpoint", "wss://host.example.com/api/v1/ext/wire/ws"},
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   "wss://host.example.com/api/v1/ext/wire/ws",
				SocketPath: "/var/run/fdbase/wire.sock",
			},
		},
		{
			name:             "zero env and zero flags defaults cleanly to ws:// reverse_ws",
			env:              nil,
			defaultTransport: TransportUnixSocket,
			want: Config{
				Transport:  TransportReverseWS,
				Endpoint:   DefaultEndpoint,
				SocketPath: "",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test-plugin", flag.ContinueOnError)
			fs.SetOutput(io.Discard)
			wf := registerFlagsWithEnv(fs, tc.defaultTransport, mapGetenv(tc.env))
			if err := fs.Parse(tc.args); err != nil {
				t.Fatalf("fs.Parse(%v): %v", tc.args, err)
			}
			got := wf.resolveWithEnv(mapGetenv(tc.env))
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestInferTransport(t *testing.T) {
	if got := InferTransport("WS://127.0.0.1:8080/ws", "", TransportUnixSocket); got != TransportReverseWS {
		t.Fatalf("expected reverse_ws for WS://, got %q", got)
	}
	if got := InferTransport("WSS://example.com/ws", "", TransportUnixSocket); got != TransportReverseWS {
		t.Fatalf("expected reverse_ws for WSS://, got %q", got)
	}
	if got := InferTransport("http://127.0.0.1:8080/http", "", TransportUnixSocket); got != TransportStreamableHTTP {
		t.Fatalf("expected streamable_http for http://, got %q", got)
	}
	if got := InferTransport("ws://127.0.0.1:8080/ws", "/tmp/a.sock", TransportReverseWS); got != TransportUnixSocket {
		t.Fatalf("expected unix_socket when socketPath set, got %q", got)
	}
	if got := InferTransport("custom-target", "", TransportUnixSocket); got != TransportUnixSocket {
		t.Fatalf("expected fallback unix_socket, got %q", got)
	}
	if got := InferTransport("", "", ""); got != TransportReverseWS {
		t.Fatalf("expected default reverse_ws when all empty, got %q", got)
	}
}
