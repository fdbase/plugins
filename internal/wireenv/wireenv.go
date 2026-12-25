package wireenv

import (
	"flag"
	"os"
	"strings"
)

const (
	// DefaultEndpoint is the default local FDBase control plane ext/wire v2 WebSocket URL.
	DefaultEndpoint = "ws://127.0.0.1:8080/api/v1/ext/wire/ws"

	EnvWireURL       = "FDBASE_WIRE_URL"
	EnvWireEndpoint  = "FDBASE_WIRE_ENDPOINT"
	EnvWireTransport = "FDBASE_WIRE_TRANSPORT"
	EnvWireSocket    = "FDBASE_WIRE_SOCKET"

	TransportReverseWS      = "reverse_ws"
	TransportUnixSocket     = "unix_socket"
	TransportStreamableHTTP = "streamable_http"
)

// Config holds resolved ext/wire v2 connection parameters for a sidecar plugin.
type Config struct {
	Transport  string
	Endpoint   string
	SocketPath string
}

// Flags binds standard -transport, -endpoint, and -socket flags on a FlagSet
// and resolves them against supervisor/user environment variables after Parse.
type Flags struct {
	fs               *flag.FlagSet
	defaultTransport string
	transport        string
	endpoint         string
	socket           string
}

// RegisterFlags registers -transport, -endpoint, and -socket on fs (defaults to flag.CommandLine).
// defaultTransport is used only as a final fallback when neither explicit transport,
// socket path, nor endpoint URL scheme determines the transport.
func RegisterFlags(fs *flag.FlagSet, defaultTransport string) *Flags {
	if fs == nil {
		fs = flag.CommandLine
	}
	return registerFlagsWithEnv(fs, defaultTransport, os.Getenv)
}

func registerFlagsWithEnv(fs *flag.FlagSet, defaultTransport string, getenv func(string) string) *Flags {
	initCfg := Resolve(ResolveInput{
		DefaultTransport: defaultTransport,
		Getenv:           getenv,
	})
	f := &Flags{
		fs:               fs,
		defaultTransport: defaultTransport,
	}
	fs.StringVar(&f.transport, "transport", initCfg.Transport, "wire v2 transport: reverse_ws | unix_socket | streamable_http (env: FDBASE_WIRE_TRANSPORT)")
	fs.StringVar(&f.endpoint, "endpoint", initCfg.Endpoint, "host Reverse WS or Streamable HTTP endpoint (env: FDBASE_WIRE_URL, FDBASE_WIRE_ENDPOINT)")
	fs.StringVar(&f.socket, "socket", initCfg.SocketPath, "host Unix Domain Socket path (env: FDBASE_WIRE_SOCKET)")
	return f
}

// Resolve computes the final Config after fs.Parse() has been called, respecting
// explicit CLI flags over environment variables and auto-detecting transport from
// endpoint scheme / socket path when transport is not explicitly configured.
func (f *Flags) Resolve() Config {
	return f.resolveWithEnv(os.Getenv)
}

func (f *Flags) resolveWithEnv(getenv func(string) string) Config {
	in := ResolveInput{
		DefaultTransport: f.defaultTransport,
		Getenv:           getenv,
	}
	f.fs.Visit(func(fl *flag.Flag) {
		switch fl.Name {
		case "transport":
			in.FlagTransport = f.transport
			in.FlagTransportSet = true
		case "endpoint":
			in.FlagEndpoint = f.endpoint
			in.FlagEndpointSet = true
		case "socket":
			in.FlagSocket = f.socket
			in.FlagSocketSet = true
		}
	})
	return Resolve(in)
}

// ResolveInput holds explicit CLI flags, environment lookup, and fallback defaults.
type ResolveInput struct {
	FlagTransport    string
	FlagTransportSet bool
	FlagEndpoint     string
	FlagEndpointSet  bool
	FlagSocket       string
	FlagSocketSet    bool
	DefaultTransport string
	Getenv           func(string) string
}

// Resolve deterministically resolves wire v2 transport, endpoint, and socket path.
func Resolve(in ResolveInput) Config {
	getenv := in.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}

	envURL := strings.TrimSpace(getenv(EnvWireURL))
	envEndpoint := strings.TrimSpace(getenv(EnvWireEndpoint))
	envTransport := strings.TrimSpace(getenv(EnvWireTransport))
	envSocket := strings.TrimSpace(getenv(EnvWireSocket))

	// 1. Endpoint priority: CLI --endpoint > FDBASE_WIRE_URL > FDBASE_WIRE_ENDPOINT > DefaultEndpoint.
	endpoint := DefaultEndpoint
	if in.FlagEndpointSet && strings.TrimSpace(in.FlagEndpoint) != "" {
		endpoint = strings.TrimSpace(in.FlagEndpoint)
	} else if envURL != "" {
		endpoint = envURL
	} else if envEndpoint != "" {
		endpoint = envEndpoint
	}

	// 2. SocketPath priority: CLI --socket > FDBASE_WIRE_SOCKET.
	socketPath := envSocket
	if in.FlagSocketSet {
		socketPath = strings.TrimSpace(in.FlagSocket)
	}

	// 3. Transport priority:
	//    a) Explicit --transport CLI flag
	//    b) Explicit FDBASE_WIRE_TRANSPORT env var
	//    c) Explicit --socket CLI flag (non-empty) -> unix_socket
	//    d) Explicit --endpoint CLI flag (non-empty) -> inferred from URL scheme
	//    e) Non-empty FDBASE_WIRE_SOCKET -> unix_socket (backwards compatibility)
	//    f) Endpoint URL scheme (ws://, wss:// -> reverse_ws; http://, https:// -> streamable_http)
	//    g) Fallback defaultTransport (or reverse_ws)
	var transport string
	switch {
	case in.FlagTransportSet && strings.TrimSpace(in.FlagTransport) != "":
		transport = strings.TrimSpace(in.FlagTransport)
	case envTransport != "":
		transport = envTransport
	case in.FlagSocketSet && socketPath != "":
		transport = TransportUnixSocket
	case in.FlagEndpointSet && strings.TrimSpace(in.FlagEndpoint) != "":
		if inferred := transportFromEndpoint(endpoint); inferred != "" {
			transport = inferred
		} else {
			transport = fallbackTransport(in.DefaultTransport)
		}
	case socketPath != "":
		transport = TransportUnixSocket
	default:
		transport = InferTransport(endpoint, socketPath, in.DefaultTransport)
	}

	return Config{
		Transport:  transport,
		Endpoint:   endpoint,
		SocketPath: socketPath,
	}
}

// InferTransport selects a wire v2 transport from socketPath and endpoint scheme
// when no explicit transport override is configured.
func InferTransport(endpoint, socketPath, defaultTransport string) string {
	if strings.TrimSpace(socketPath) != "" {
		return TransportUnixSocket
	}
	if inferred := transportFromEndpoint(endpoint); inferred != "" {
		return inferred
	}
	return fallbackTransport(defaultTransport)
}

func transportFromEndpoint(endpoint string) string {
	lower := strings.ToLower(strings.TrimSpace(endpoint))
	switch {
	case strings.HasPrefix(lower, "ws://"), strings.HasPrefix(lower, "wss://"):
		return TransportReverseWS
	case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"):
		return TransportStreamableHTTP
	default:
		return ""
	}
}

func fallbackTransport(defaultTransport string) string {
	if t := strings.TrimSpace(defaultTransport); t != "" {
		return t
	}
	return TransportReverseWS
}
