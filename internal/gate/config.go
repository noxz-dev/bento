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

// Config is what one environment may reach. It holds no secret.
type Config struct {
	Env      string    `json:"env"`
	Ingress  []Target  `json:"ingress"`  // services and ports a runner stream may reach
	Forwards []Forward `json:"forwards"` // TCP by listen port
	Shared   []Shared  `json:"shared"`   // HTTP by Host header
	Egress   []Allow   `json:"egress"`   // HTTP proxy allowlist
}

type Target struct {
	Service string `json:"service"`
	Port    int    `json:"port"`
}

// Forward listens on Port and connects to Upstream (host:port).
type Forward struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Upstream string `json:"upstream"`
	Private  bool   `json:"private"` // Upstream may be a private address
}

// Shared is an HTTP service outside the environment, known inside as Name.
type Shared struct {
	Name     string `json:"name"`
	Port     int    `json:"port"`
	Upstream string `json:"upstream"` // URL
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
