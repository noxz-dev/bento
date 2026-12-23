// Package gate is the only way into and out of an environment. One gate runs as
// a container per environment, attached to its internal network and to one more
// network that reaches the outside.
package gate

// ConfigEnv is the environment variable that holds the gate's Config as JSON.
const ConfigEnv = "BENTO_GATE_CONFIG"

const (
	IngressPort = 19000 // published on a loopback port of the host
	ProxyPort   = 3128
)

// Config is what one environment may reach.
type Config struct {
	Env      string    `json:"env"`
	Ingress  []Target  `json:"ingress"`  // services and ports a runner stream may reach
	Forwards []Forward `json:"forwards"` // TCP by listen port
	Shared   []Shared  `json:"shared"`   // HTTP by Host header
	Egress   []Allow   `json:"egress"`   // HTTP proxy allowlist
	// TunnelKey is set on a host without the shared servers: the runner that knows
	// it may offer connections to them. It is the only secret here.
	TunnelKey string `json:"tunnel_key,omitempty"`
}

type Target struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
}

// Forward listens on Port and connects to Upstream (host:port), or through the
// runner to what the control service knows as Name and Port.
type Forward struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Upstream string `json:"upstream"`
	Private  bool   `json:"private"` // Upstream may be a private address
	Tunnel   bool   `json:"tunnel,omitempty"`
}

// Shared is an HTTP service outside the environment, known inside as Name.
type Shared struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Upstream string `json:"upstream"` // URL
	Tunnel   bool   `json:"tunnel,omitempty"`
	// Refuse are paths that only the control service may call, each with everything
	// below it. They begin with / and are written as the caller inside sends them,
	// without the path of Upstream.
	Refuse []string `json:"refuse,omitempty"`
}

// Allow is one allowed destination of the HTTP proxy.
type Allow struct {
	Host    string `json:"host"`    // may start with "*."
	Port    int    `json:"port"`    // 0: 80 and 443
	Private bool   `json:"private"` // private addresses are allowed for this host
}
