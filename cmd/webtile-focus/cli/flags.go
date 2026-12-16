package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/netip"
	"net/url"
	"runtime"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/config"
	"github.com/webtile-oss/focus/internal/daemon"
	"github.com/webtile-oss/focus/internal/ferr"
)

// Shared flag names and environment variables for daemon transport and runtime settings.
const (
	flagStandalone   = "standalone"
	flagSocket       = "socket"
	flagTCP          = "tcp"
	flagListen       = "listen"
	flagDaemonURL    = "daemon-url"
	flagAuthToken    = "auth-token"
	flagAllowedHosts = "allowed-hosts"
	flagIdleTimeout  = "idle-timeout"
	flagAutoStarted  = "auto-started"

	flagLogLevel      = "log-level"
	flagIdleEvict     = "idle-evict"
	flagSettleTimeout = "settle-timeout"
	flagMaxOpenDocs   = "max-open-docs"
	flagTrustFile     = "trust-file"

	envSocket            = "WEBTILE_FOCUS_SOCKET"
	envListen            = "WEBTILE_FOCUS_LISTEN"
	envDaemonURL         = "WEBTILE_FOCUS_DAEMON_URL"
	envAllowInsecureHTTP = "WEBTILE_FOCUS_ALLOW_INSECURE_HTTP"
	envAuthToken         = "WEBTILE_FOCUS_AUTH_TOKEN" //nolint:gosec // G101: environment variable name, not a credential.
	envDaemonIdle        = "WEBTILE_FOCUS_DAEMON_IDLE"
	envTrustFile         = "WEBTILE_FOCUS_TRUST_FILE"
)

// runtimeFlagEnvNames maps each shared runtime flag to the WEBTILE_FOCUS_* environment variable it overrides.
var runtimeFlagEnvNames = map[string]string{
	flagLogLevel:      brand.EnvVar("LOG_LEVEL"),
	flagIdleEvict:     brand.EnvVar("IDLE_EVICT"),
	flagSettleTimeout: brand.EnvVar("SETTLE_TIMEOUT"),
	flagMaxOpenDocs:   brand.EnvVar("MAX_OPEN_DOCS"),
	flagTrustFile:     envTrustFile,
	flagIdleTimeout:   envDaemonIdle,
}

// clientOwnFlags lists flags consumed locally by a CLI client command and never forwarded to an auto-started daemon.
var clientOwnFlags = map[string]bool{
	flagStandalone: true,
	flagSocket:     true,
	flagTCP:        true,
	flagListen:     true,
	flagDaemonURL:  true,
	flagAuthToken:  true,
}

// stringList collects repeatable string flag values.
type stringList []string

// String returns the values joined by commas for flag help output.
func (l *stringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ",")
}

// Set appends one value.
func (l *stringList) Set(value string) error {
	*l = append(*l, value)
	return nil
}

// csvStringList collects repeatable or comma-separated string flag values.
type csvStringList []string

// String returns the values joined by commas for flag help output.
func (l *csvStringList) String() string {
	if l == nil {
		return ""
	}
	return strings.Join(*l, ",")
}

// Set splits comma-separated entries and appends non-empty trimmed values.
func (l *csvStringList) Set(value string) error {
	for raw := range strings.SplitSeq(value, ",") {
		item := strings.TrimSpace(raw)
		if item != "" {
			*l = append(*l, item)
		}
	}
	return nil
}

// runtimeFlags holds shared engine/logging configuration flags bound to a FlagSet.
type runtimeFlags struct {
	logLevel      string
	idleEvict     time.Duration
	settleTimeout time.Duration
	maxOpenDocs   int
	trustFile     string
}

// bindRuntimeFlags registers shared engine/logging flags on fs.
func bindRuntimeFlags(fs *flag.FlagSet) *runtimeFlags {
	def := config.Default()
	r := &runtimeFlags{}
	fs.StringVar(&r.logLevel, flagLogLevel, def.LogLevel, "log level: debug, info, warn, or error")
	fs.DurationVar(&r.idleEvict, flagIdleEvict, def.IdleEvict, "idle duration before language servers shut down (0 disables)")
	fs.DurationVar(&r.settleTimeout, flagSettleTimeout, def.SettleTimeout, "default diagnostics settle timeout")
	fs.IntVar(&r.maxOpenDocs, flagMaxOpenDocs, def.MaxOpenDocs, "maximum open documents per language server (LRU cap)")
	fs.StringVar(&r.trustFile, flagTrustFile, def.TrustFile, "workspace trust store file path")
	return r
}

// resolve merges built-in defaults, WEBTILE_FOCUS_* environment variables, and explicit flags.
func (r *runtimeFlags) resolve(fs *flag.FlagSet, getenv func(string) string) (config.Config, error) {
	explicit := visitedFlags(fs)
	cfg, err := config.FromEnv(func(key string) string {
		for name, env := range runtimeFlagEnvNames {
			if env == key && explicit[name] {
				return ""
			}
		}
		return getenv(key)
	})
	if err != nil {
		return config.Config{}, err
	}
	if explicit[flagLogLevel] {
		cfg.LogLevel = strings.ToLower(strings.TrimSpace(r.logLevel))
	}
	if explicit[flagIdleEvict] {
		cfg.IdleEvict = r.idleEvict
	}
	if explicit[flagSettleTimeout] {
		cfg.SettleTimeout = r.settleTimeout
	}
	if explicit[flagMaxOpenDocs] {
		cfg.MaxOpenDocs = r.maxOpenDocs
	}
	if explicit[flagTrustFile] {
		cfg.TrustFile = strings.TrimSpace(r.trustFile)
	}
	if err := cfg.Validate(); err != nil {
		return config.Config{}, err
	}
	return cfg, nil
}

// daemonClientFlags holds flags for selecting standalone execution or a daemon endpoint.
type daemonClientFlags struct {
	standalone bool
	socket     string
	tcp        bool
	listen     string
	daemonURL  string
	authToken  string
}

// bindDaemonClientFlags registers standalone and daemon-connection flags on fs.
func bindDaemonClientFlags(fs *flag.FlagSet, includeStandalone bool) *daemonClientFlags {
	d := &daemonClientFlags{}
	if includeStandalone {
		fs.BoolVar(&d.standalone, flagStandalone, false, "run in-process without connecting to or starting a daemon")
	}
	fs.StringVar(&d.socket, flagSocket, "", "daemon Unix socket path; empty uses $XDG_RUNTIME_DIR/webtile/focus/daemon.sock")
	fs.BoolVar(&d.tcp, flagTCP, false, "connect to the daemon over TCP at --listen instead of Unix socket")
	fs.StringVar(&d.listen, flagListen, config.DefaultListenAddr, "daemon TCP address or https:// URL; non-loopback endpoints require --auth-token")
	fs.StringVar(&d.daemonURL, flagDaemonURL, "", "remote daemon URL (https:// recommended; plaintext http:// on non-loopback requires "+envAllowInsecureHTTP+"=1)")
	fs.StringVar(&d.authToken, flagAuthToken, "", "Bearer token for an authenticated TCP/HTTPS daemon")
	return d
}

// daemonClientSettings holds resolved daemon connection settings.
type daemonClientSettings struct {
	standalone        bool
	socket            string
	socketExplicit    bool
	tcp               bool
	listen            string
	listenExplicit    bool
	daemonURL         string
	allowInsecureHTTP bool
	authToken         string
}

// resolvedRemoteEndpoint describes a validated HTTP/HTTPS daemon endpoint derived from client settings.
type resolvedRemoteEndpoint struct {
	baseURL  string
	display  string
	loopback bool
	isURL    bool
}

// resolve applies flag > env > default precedence for daemon client settings.
func (d *daemonClientFlags) resolve(fs *flag.FlagSet, getenv func(string) string) daemonClientSettings {
	explicit := visitedFlags(fs)
	envSock := strings.TrimSpace(getenv(envSocket))
	envLst := strings.TrimSpace(getenv(envListen))
	envURL := strings.TrimSpace(getenv(envDaemonURL))
	envTok := strings.TrimSpace(getenv(envAuthToken))
	allowHTTP := strings.TrimSpace(getenv(envAllowInsecureHTTP)) == "1"
	return daemonClientSettings{
		standalone:        d.standalone,
		socket:            flagOrEnv(explicit[flagSocket], strings.TrimSpace(d.socket), envSock, daemon.DefaultSocketPathWith(getenv)),
		socketExplicit:    explicit[flagSocket] || envSock != "",
		tcp:               d.tcp,
		listen:            flagOrEnv(explicit[flagListen], strings.TrimSpace(d.listen), envLst, config.DefaultListenAddr),
		listenExplicit:    explicit[flagListen] || envLst != "",
		daemonURL:         flagOrEnv(explicit[flagDaemonURL], strings.TrimSpace(d.daemonURL), envURL, ""),
		allowInsecureHTTP: allowHTTP,
		authToken:         flagOrEnv(explicit[flagAuthToken], strings.TrimSpace(d.authToken), envTok, ""),
	}
}

// validate rejects malformed --listen/--daemon-url addresses, unauthenticated non-loopback endpoints,
// and plaintext HTTP connections to remote non-loopback daemons unless explicitly overridden.
func (s daemonClientSettings) validate() error {
	if s.standalone {
		return nil
	}
	if s.daemonURL != "" && s.socketExplicit {
		return ferr.New(ferr.CodeInvalidRequest, "--daemon-url cannot be combined with --socket")
	}
	if s.socketExplicit && s.socket != "" && runtime.GOOS != "windows" {
		if err := daemon.CheckSocketPath(s.socket); err != nil {
			return fmt.Errorf("--socket: %w", err)
		}
	}
	if s.daemonURL == "" && strings.EqualFold(s.listen, "off") {
		if s.socketPath() == "" {
			return fmt.Errorf("--listen cannot be %q when TCP is selected", s.listen)
		}
		return nil
	}
	ep, err := s.resolveRemoteEndpoint()
	if err != nil {
		return err
	}
	if !ep.loopback && s.authToken == "" {
		return fmt.Errorf("a non-loopback daemon endpoint requires --auth-token or %s", envAuthToken)
	}
	return nil
}

// resolveRemoteEndpoint parses s.daemonURL (or s.listen) into a validated base URL and enforces
// TLS for non-loopback remote endpoints unless WEBTILE_FOCUS_ALLOW_INSECURE_HTTP=1 is set.
func (s daemonClientSettings) resolveRemoteEndpoint() (resolvedRemoteEndpoint, error) {
	raw := strings.TrimSpace(s.daemonURL)
	asURL := raw != ""
	if !asURL {
		raw = strings.TrimSpace(s.listen)
		asURL = strings.Contains(raw, "://")
	}
	if asURL {
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Opaque != "" || u.User != nil {
			return resolvedRemoteEndpoint{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("invalid daemon URL %q (expected https://host[:port] or http://127.0.0.1:port)", raw))
		}
		scheme := strings.ToLower(u.Scheme)
		if scheme != "https" && scheme != "http" {
			return resolvedRemoteEndpoint{}, ferr.New(ferr.CodeInvalidRequest, fmt.Sprintf("daemon URL %q must use https:// or http://", raw))
		}
		u.Scheme = scheme
		baseURL := strings.TrimRight(u.String(), "/")
		loopback := isLoopbackHost(u.Hostname())
		if scheme == "http" && !loopback && !s.allowInsecureHTTP {
			return resolvedRemoteEndpoint{}, ferr.New(
				ferr.CodeInvalidRequest,
				fmt.Sprintf("refusing plaintext http:// connection to remote daemon %q: use https://, an SSH tunnel to localhost, or set %s=1 to override", baseURL, envAllowInsecureHTTP),
			)
		}
		return resolvedRemoteEndpoint{
			baseURL:  baseURL,
			display:  baseURL,
			loopback: loopback,
			isURL:    true,
		}, nil
	}

	loopback, err := daemon.IsLoopback(raw)
	if err != nil {
		return resolvedRemoteEndpoint{}, fmt.Errorf("--listen: %w", err)
	}
	if !loopback && !s.allowInsecureHTTP {
		return resolvedRemoteEndpoint{}, ferr.New(
			ferr.CodeInvalidRequest,
			fmt.Sprintf("refusing plaintext http:// connection to remote daemon %q: use --daemon-url https://..., an SSH tunnel to localhost, or set %s=1 to override", raw, envAllowInsecureHTTP),
		)
	}
	return resolvedRemoteEndpoint{
		baseURL:  "http://" + raw,
		display:  raw,
		loopback: loopback,
		isURL:    false,
	}, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.Unmap().WithZone("").IsLoopback()
}

// socketPath returns the Unix socket path to connect to, or "" when TCP/HTTPS should be used.
func (s daemonClientSettings) socketPath() string {
	if s.daemonURL != "" || s.tcp || runtime.GOOS == "windows" {
		return ""
	}
	if s.listenExplicit && !s.socketExplicit {
		return ""
	}
	return s.socket
}

// daemonEnv returns environment entries passed to an auto-started TCP daemon so tokens stay off argv.
func (s daemonClientSettings) daemonEnv() []string {
	if s.socketPath() != "" || s.authToken == "" {
		return nil
	}
	return []string{envAuthToken + "=" + s.authToken}
}

// explicitRuntimeFlags returns shared runtime flags explicitly set on fs, in flag order.
func explicitRuntimeFlags(fs *flag.FlagSet) []*flag.Flag {
	var set []*flag.Flag
	fs.Visit(func(f *flag.Flag) {
		if _, ok := runtimeFlagEnvNames[f.Name]; ok && !clientOwnFlags[f.Name] {
			set = append(set, f)
		}
	})
	return set
}

// runtimeArgs encodes explicit runtime flags as "--name=value" arguments for an auto-started daemon.
func runtimeArgs(flags []*flag.Flag) []string {
	if len(flags) == 0 {
		return nil
	}
	args := make([]string, 0, len(flags))
	for _, f := range flags {
		args = append(args, "--"+f.Name+"="+f.Value.String())
	}
	return args
}

// flagNames joins flag names with commas without exposing their values.
func flagNames(flags []*flag.Flag) string {
	names := make([]string, 0, len(flags))
	for _, f := range flags {
		names = append(names, f.Name)
	}
	return strings.Join(names, ",")
}

// visitedFlags returns the set of flag names explicitly provided to fs.
func visitedFlags(fs *flag.FlagSet) map[string]bool {
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) { explicit[f.Name] = true })
	return explicit
}

// flagOrEnv returns flagValue when explicit, else envValue when non-empty, else fallback.
func flagOrEnv(explicit bool, flagValue, envValue, fallback string) string {
	switch {
	case explicit:
		return flagValue
	case envValue != "":
		return envValue
	default:
		return fallback
	}
}

// newLogger builds a text slog.Logger writing to w at cfg.LogLevel.
func newLogger(w io.Writer, levelText string) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(levelText)); err != nil {
		return nil, err
	}
	return slog.New(slog.NewTextHandler(w, &slog.HandlerOptions{Level: level})), nil
}

// parseArgs parses flags interspersed with positional arguments and respects the "--" terminator.
func parseArgs(fs *flag.FlagSet, args []string) ([]string, error) {
	var positional []string
	for i := 0; i < len(args); {
		arg := args[i]
		if arg == "--" {
			positional = append(positional, args[i+1:]...)
			return positional, nil
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			positional = append(positional, arg)
			i++
			continue
		}
		name := strings.TrimLeft(arg, "-")
		if strings.ContainsRune(name, '=') {
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		f := fs.Lookup(name)
		if f == nil {
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); ok && bf.IsBoolFlag() {
			if err := fs.Parse(args[i : i+1]); err != nil {
				return nil, err
			}
			i++
			continue
		}
		end := min(i+2, len(args))
		if err := fs.Parse(args[i:end]); err != nil {
			return nil, err
		}
		i = end
	}
	return positional, nil
}

// writeJSON writes v as pretty-printed, unescaped JSON to w.
func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// writeCompactJSON writes v as single-line unescaped JSON to w.
func writeCompactJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	return enc.Encode(v)
}
