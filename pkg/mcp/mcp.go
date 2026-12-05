// Package mcp runs the Audius MCP server as a sidecar of the Open Audio
// Validator Node.
//
// The MCP server (packages/audius-mcp in AudiusProject/apps) is TypeScript on
// @audius/sdk. Rather than port it, the node image carries a Node.js runtime
// and a single-file build of it, and this package starts that process next to
// the node and keeps it running. The node's echo server proxies the MCP
// routes to it (see Routes), so it is reachable at https://<node>/mcp and
// needs no port, certificate or DNS name of its own.
//
// It is off unless OPENAUDIO_MCP_ENABLED=true.
package mcp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	oaenv "github.com/OpenAudio/go-openaudio/pkg/env"
	"go.uber.org/zap"
)

const (
	// BasePath is where the node serves the MCP server. The MCP endpoint is
	// the path itself; the OAuth routes live under it.
	BasePath = "/mcp"

	defaultNodeBinary = "/usr/local/bin/node"
	defaultEntry      = "/opt/audius-mcp/audius-mcp.mjs"
	defaultPort       = 3333

	minBackoff = 2 * time.Second
	maxBackoff = 2 * time.Minute
	// A run that lasts this long counts as healthy and resets the backoff.
	healthyRun = 5 * time.Minute
)

// Config is how the node runs the sidecar.
type Config struct {
	Enabled bool
	// NodeBinary and Entry are the Node.js runtime and the bundled server.
	NodeBinary string
	Entry      string
	// Port is the loopback port the sidecar listens on. Only the node's
	// proxy reaches it.
	Port int
	// PublicURL is https://<node endpoint>/mcp. It is also the Audius OAuth
	// redirect base, so <PublicURL>/callback must be registered on the
	// developer app that APIKey names.
	PublicURL string
	// APIKey is the Audius developer app key (its address). It is the OAuth
	// client_id and the api_key the Audius API counts requests against. It
	// is public, not a secret: it appears in every sign-in URL.
	APIKey string
	// Environment is the @audius/sdk environment: production or development.
	Environment string
	// MaxUploadMB caps one upload_track download.
	MaxUploadMB int
}

// ConfigFromEnv reads the sidecar config. nodeEndpoint is the node's public
// URL (the same one it registers on chain).
func ConfigFromEnv(nodeEndpoint *url.URL) Config {
	public := *nodeEndpoint
	public.Path = BasePath
	public.RawQuery = ""
	public.Fragment = ""
	return Config{
		Enabled:     oaenv.Bool("OPENAUDIO_MCP_ENABLED"),
		NodeBinary:  oaenv.Get(defaultNodeBinary, "OPENAUDIO_MCP_NODE_BINARY"),
		Entry:       oaenv.Get(defaultEntry, "OPENAUDIO_MCP_ENTRY"),
		Port:        oaenv.GetInt(defaultPort, "OPENAUDIO_MCP_PORT"),
		PublicURL:   public.String(),
		APIKey:      oaenv.String("OPENAUDIO_MCP_API_KEY"),
		Environment: sdkEnvironment(oaenv.Get("prod", "OPENAUDIO_ENV")),
		MaxUploadMB: oaenv.GetInt(0, "OPENAUDIO_MCP_MAX_UPLOAD_MB"),
	}
}

func sdkEnvironment(network string) string {
	switch strings.ToLower(network) {
	case "prod", "production", "mainnet":
		return "production"
	default:
		return "development"
	}
}

// Validate reports why the sidecar cannot start, or nil.
func (c Config) Validate() error {
	if c.APIKey == "" {
		return errors.New("OPENAUDIO_MCP_API_KEY is not set")
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Host == "" {
		return fmt.Errorf("node endpoint %q is not a URL", c.PublicURL)
	}
	if u.Scheme != "https" && u.Hostname() != "localhost" {
		// MCP clients refuse an OAuth issuer that is not https.
		return fmt.Errorf("node endpoint %q is not https", c.PublicURL)
	}
	if c.Port <= 0 || c.Port > 65535 {
		return fmt.Errorf("OPENAUDIO_MCP_PORT %d is not a port", c.Port)
	}
	for _, path := range []string{c.NodeBinary, c.Entry} {
		if _, err := os.Stat(path); err != nil {
			return fmt.Errorf("%s is missing from this image: %w", path, err)
		}
	}
	return nil
}

// TargetURL is where the node proxies MCP requests.
func (c Config) TargetURL() string {
	return "http://127.0.0.1:" + strconv.Itoa(c.Port)
}

// Routes are the node paths that belong to the sidecar: the MCP endpoint, the
// OAuth routes under it, and the two discovery documents that RFC 8414 and
// RFC 9728 put at the host root with the path appended.
func Routes() []string {
	return []string{
		BasePath,
		BasePath + "/*",
		"/.well-known/oauth-authorization-server" + BasePath,
		"/.well-known/oauth-protected-resource" + BasePath,
	}
}

func (c Config) env() []string {
	env := []string{
		"NODE_ENV=production",
		"AUDIUS_API_KEY=" + c.APIKey,
		"AUDIUS_ENVIRONMENT=" + c.Environment,
		"PUBLIC_URL=" + c.PublicURL,
		"PORT=" + strconv.Itoa(c.Port),
		"LISTEN_HOST=127.0.0.1",
	}
	if c.MaxUploadMB > 0 {
		env = append(env, "MAX_UPLOAD_MB="+strconv.Itoa(c.MaxUploadMB))
	}
	// Pass through what Node needs to find certificates and proxies, and
	// nothing else of the node's environment: the node's keys stay out.
	for _, key := range []string{"PATH", "HOME", "TZ", "HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "NODE_EXTRA_CA_CERTS", "SSL_CERT_FILE"} {
		if v, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+v)
		}
	}
	return env
}

// Run starts the sidecar and restarts it when it exits, with backoff, until
// ctx is done. It returns nil at once when the sidecar is disabled. When it is
// enabled but misconfigured it logs why and returns nil too, because the
// node's service runner treats an error as a crash and restarts the service,
// which would not fix a missing key or file.
func Run(ctx context.Context, cfg Config, logger *zap.Logger) error {
	if !cfg.Enabled {
		return nil
	}
	logger = logger.With(zap.String("service", "mcp"))
	if err := cfg.Validate(); err != nil {
		logger.Error("MCP server enabled but cannot start", zap.Error(err))
		return nil
	}
	logger.Info("starting MCP server",
		zap.String("public_url", cfg.PublicURL),
		zap.String("redirect_uri", cfg.PublicURL+"/callback"),
		zap.String("environment", cfg.Environment))

	backoff := minBackoff
	for {
		started := time.Now()
		err := runOnce(ctx, cfg, logger)
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(started) >= healthyRun {
			backoff = minBackoff
		}
		logger.Warn("MCP server exited, restarting",
			zap.Error(err), zap.Duration("in", backoff))
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, maxBackoff)
	}
}

func runOnce(ctx context.Context, cfg Config, logger *zap.Logger) error {
	// --no-deprecation keeps warnings from bundled dependencies out of the
	// node's logs.
	cmd := exec.CommandContext(ctx, cfg.NodeBinary, "--no-deprecation", cfg.Entry)
	cmd.Env = cfg.env()
	setParentDeathSignal(cmd)
	// On shutdown, ask the server to close its sessions before killing it.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 10 * time.Second

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	go pipeLogs(stdout, logger.Info)
	go pipeLogs(stderr, logger.Warn)
	return cmd.Wait()
}

func pipeLogs(r io.Reader, log func(string, ...zap.Field)) {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 1024*1024)
	for scanner.Scan() {
		log(scanner.Text())
	}
}
