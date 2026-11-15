// Package config resolves Local Model Works settings from LMW_ environment
// variables with sane single-operator defaults.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	EnvHTTPAddr  = "LMW_HTTP_ADDR"
	EnvNodeAddr = "LMW_NODE_ADDR"
	EnvPeerAddr  = "LMW_PEER_ADDR"
	// EnvPeerAdvertise is the routable host:port a remote source dials;
	// empty falls back to PeerAddr when it names an explicit host.
	EnvPeerAdvertise          = "LMW_PEER_ADVERTISE"
	EnvServerName             = "LMW_SERVER_NAME"
	EnvStateRoot              = "LMW_STATE_ROOT"
	EnvConfigDir              = "LMW_CONFIG_DIR"
	EnvSessionTTL             = "LMW_SESSION_TTL"
	EnvPublicOrigin           = "LMW_PUBLIC_ORIGIN"
	EnvCodexBinary            = "LMW_CODEX_BINARY"
	EnvPublicNodeURL         = "LMW_PUBLIC_NODE_URL"
	EnvNodeServer            = "LMW_NODE_SERVER"
	EnvNodeCASha256          = "LMW_NODE_CA_SHA256"
	EnvNodeToken             = "LMW_NODE_TOKEN"
	EnvNodeStateRoot         = "LMW_NODE_STATE_ROOT"
	EnvNodeDockerSock        = "LMW_NODE_DOCKER_SOCKET"
	EnvNodeWorkspace         = "LMW_NODE_WORKSPACE"
	EnvNodeCacheRoots        = "LMW_NODE_CACHE_ROOTS"
	EnvNodeTeleInt           = "LMW_NODE_TELEMETRY_INTERVAL"
	EnvNodeUpstreamExecution = "LMW_NODE_UPSTREAM_EXECUTION"
	EnvNodeAdvertiseAddress  = "LMW_NODE_ADVERTISE_ADDRESS"
	EnvNodeAdvertiseIface    = "LMW_NODE_ADVERTISE_INTERFACE"
)

// Server holds controller-plane settings.
type Server struct {
	HTTPAddr       string        // browser/CLI listener, default 127.0.0.1:9000
	NodeAddr      string        // agent mTLS listener, default :9443
	PeerAddr       string        // peer-transfer port hint, default :9444
	StateRoot      string        // default /var/lib/local-model-works
	ConfigDir      string        // default /etc/local-model-works
	SessionTTL     time.Duration // default 12h
	ServerName     string        // TLS name for the server leaf cert, default localhost
	PublicOrigin   string        // required HTTPS browser origin, e.g. https://lmw.tailnet.ts.net
	PublicNodeURL string        // required HTTPS mTLS agent URL, e.g. https://lmw.tailnet.ts.net:9443
	CodexBinary    string        // native Codex CLI path; default resolves codex from PATH

}

// Node holds node-agent settings.
type Node struct {
	ServerURL         string        // controller agent listener, e.g. https://<tailnet>:9443
	CASha256          string        // pinned CA fingerprint (hex)
	Token             string        // one-time enrollment token (first run only)
	PeerAddr          string        // peer-transfer listener, default :9444
	PeerAdvertise     string        // routable peer host:port; "" = derive from PeerAddr
	AdvertiseAddress  string        // explicit serving IP; empty uses inventory address selection
	AdvertiseIface    string        // interface whose current IPv4 is the serving IP; AdvertiseAddress wins
	StateRoot         string        // default /var/lib/local-model-works-node
	DockerSocket      string        // default /var/run/docker.sock
	Workspace         string        // default <StateRoot>/workspace
	CacheRoots        []string      // existing model/cache roots reported as placements
	TelemetryInt      time.Duration // sample interval, default 1s
	UpstreamExecution bool          // node-administrator permission for reviewed host commands; default false
}

func envStr(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

// LoadServer reads controller settings.
func LoadServer() Server {
	return Server{
		HTTPAddr:       envStr(EnvHTTPAddr, "127.0.0.1:9000"),
		NodeAddr:      envStr(EnvNodeAddr, ":9443"),
		PeerAddr:       envStr(EnvPeerAddr, ":9444"),
		StateRoot:      envStr(EnvStateRoot, "/var/lib/local-model-works"),
		ConfigDir:      envStr(EnvConfigDir, "/etc/local-model-works"),
		SessionTTL:     sessionTTL(),
		ServerName:     envStr(EnvServerName, "localhost"),
		PublicOrigin:   strings.TrimSpace(os.Getenv(EnvPublicOrigin)),
		PublicNodeURL: strings.TrimSpace(os.Getenv(EnvPublicNodeURL)),
		CodexBinary:    strings.TrimSpace(envStr(EnvCodexBinary, "codex")),
	}
}

// NormalizedPublicOrigin validates the required browser origin and returns its
// canonical scheme-and-host form for exact Origin-header comparisons.
func (s Server) NormalizedPublicOrigin() (string, error) {
	if s.PublicOrigin == "" {
		return "", fmt.Errorf("%s is required", EnvPublicOrigin)
	}
	parsed, err := url.Parse(s.PublicOrigin)
	if err != nil {
		return "", fmt.Errorf("%s: %w", EnvPublicOrigin, err)
	}
	if parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s must be an absolute HTTPS origin", EnvPublicOrigin)
	}
	return "https://" + strings.ToLower(parsed.Host), nil
}

// NormalizedPublicNodeURL validates the enrollment URL and binds its host to
// the certificate identity used by the mTLS agent listener.
func (s Server) NormalizedPublicNodeURL() (string, error) {
	if s.PublicNodeURL == "" {
		return "", fmt.Errorf("%s is required", EnvPublicNodeURL)
	}
	parsed, err := url.Parse(s.PublicNodeURL)
	if err != nil {
		return "", fmt.Errorf("%s: %w", EnvPublicNodeURL, err)
	}
	if parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil ||
		(parsed.Path != "" && parsed.Path != "/") || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("%s must be an absolute HTTPS URL without a path", EnvPublicNodeURL)
	}
	if !strings.EqualFold(parsed.Hostname(), s.ServerName) {
		return "", fmt.Errorf("%s hostname must match %s", EnvPublicNodeURL, EnvServerName)
	}
	return "https://" + strings.ToLower(parsed.Host), nil
}

func sessionTTL() time.Duration {
	v := os.Getenv(EnvSessionTTL)
	if v == "" {
		return 12 * time.Hour
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 12 * time.Hour
	}
	return d
}

// LoadNode reads node-agent settings.
func LoadNode() (Node, error) {
	a := Node{
		ServerURL:        envStr(EnvNodeServer, ""),
		CASha256:         envStr(EnvNodeCASha256, ""),
		Token:            envStr(EnvNodeToken, ""),
		PeerAddr:         envStr(EnvPeerAddr, ":9444"),
		PeerAdvertise:    envStr(EnvPeerAdvertise, ""),
		AdvertiseAddress: envStr(EnvNodeAdvertiseAddress, ""),
		AdvertiseIface:   envStr(EnvNodeAdvertiseIface, ""),
		StateRoot:        envStr(EnvNodeStateRoot, "/var/lib/local-model-works-node"),
		DockerSocket:     envStr(EnvNodeDockerSock, "/var/run/docker.sock"),
		Workspace:        envStr(EnvNodeWorkspace, ""),
		CacheRoots:       splitColonList(os.Getenv(EnvNodeCacheRoots)),
		TelemetryInt:     time.Second,
	}
	if a.AdvertiseAddress != "" {
		ip := net.ParseIP(a.AdvertiseAddress)
		if ip == nil || ip.IsLoopback() || !ip.IsGlobalUnicast() {
			return a, fmt.Errorf("%s: must be a non-loopback unicast IP address", EnvNodeAdvertiseAddress)
		}
	}
	switch v := os.Getenv(EnvNodeUpstreamExecution); v {
	case "", "false":
	case "true":
		a.UpstreamExecution = true
	default:
		return a, fmt.Errorf("%s: must be true or false, got %q", EnvNodeUpstreamExecution, v)
	}
	if a.Workspace == "" {
		a.Workspace = a.StateRoot + "/workspace"
	}
	if v := os.Getenv(EnvNodeTeleInt); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < 100*time.Millisecond {
			return a, fmt.Errorf("LMW_NODE_TELEMETRY_INTERVAL: invalid duration %q", v)
		}
		a.TelemetryInt = d
	}
	return a, nil
}

func splitColonList(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ':' {
			if i > start {
				out = append(out, s[start:i])
			}
			start = i + 1
		}
	}
	if start < len(s) {
		out = append(out, s[start:])
	}
	return out
}

// Paths under a server state root.
func (s Server) DBPath() string        { return s.StateRoot + "/lmw.db" }
func (s Server) CAKeyPath() string     { return s.StateRoot + "/ca/ca.key.pem" }
func (s Server) CACertPath() string    { return s.StateRoot + "/ca/ca.cert.pem" }
func (s Server) SecretKeyPath() string { return s.StateRoot + "/secrets.key" }
func (s Server) RecipeRoot() string    { return s.StateRoot + "/recipes" }
func (s Server) RunRoot() string       { return s.StateRoot + "/runs" }

// CatalogRoot is the on-disk first-party catalog.
func (s Server) CatalogRoot() string { return s.StateRoot + "/catalog" }

// Paths under an agent state root.
func (a Node) NodeCertPath() string { return a.StateRoot + "/node.cert.pem" }
func (a Node) NodeKeyPath() string  { return a.StateRoot + "/node.key.pem" }
func (a Node) CADir() string        { return a.StateRoot + "/ca" }
func (a Node) TransferDir() string  { return a.StateRoot + "/transfers" }
func (a Node) LogDir() string       { return a.StateRoot + "/logs" }

// PeerAdvertiseAddr is the routable peer-transfer address a remote node
// dials. Bind addresses (":9444", "0.0.0.0:9444") carry no host, so with no
// explicit advertise configured they yield "" (node cannot receive from
// peers until LMW_PEER_ADVERTISE is set).
func (a Node) PeerAdvertiseAddr() string {
	if a.PeerAdvertise != "" {
		return a.PeerAdvertise
	}
	host, _, err := net.SplitHostPort(a.PeerAddr)
	if err != nil {
		return ""
	}
	if host == "" || host == "0.0.0.0" || host == "::" || host == "[::]" {
		return ""
	}
	return a.PeerAddr
}
