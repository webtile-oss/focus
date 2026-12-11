package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

// ErrDaemonUnreachable reports that the client failed to establish a connection to the daemon
// (for example, a missing Unix socket or refused TCP connection) before any request bytes were sent.
var ErrDaemonUnreachable = errors.New("daemon: unreachable")

const (
	dialTimeout     = 5 * time.Second
	maxIdleConns    = 16
	idleConnTimeout = 90 * time.Second
)

// maxResponseBytes bounds the maximum HTTP response body accepted by Client. Variable for tests.
var maxResponseBytes int64 = 64 << 20

// knownCodes lists every typed ferr.Code preserved across the daemon HTTP boundary.
var knownCodes = map[ferr.Code]bool{
	ferr.CodeInvalidRequest:     true,
	ferr.CodeNotFound:           true,
	ferr.CodeSymbolNotFound:     true,
	ferr.CodeServerUnavailable:  true,
	ferr.CodeWorkspaceUntrusted: true,
	ferr.CodeTimeout:            true,
	ferr.CodeDaemonUnavailable:  true,
	ferr.CodeUnauthorized:       true,
	ferr.CodeLSPProtocol:        true,
	ferr.CodeInternal:           true,
}

// ClientOptions configures NewClient.
type ClientOptions struct {
	// SocketPath connects over a Unix domain socket. When set, BaseURL is ignored.
	SocketPath string
	// BaseURL connects over HTTP TCP (for example "http://127.0.0.1:4243") when SocketPath is empty.
	BaseURL string
	// AuthToken is sent as "Authorization: Bearer <token>" when non-empty.
	AuthToken string
	// Logger receives debug records of transport or decode errors. Defaults to slog.Default().
	Logger *slog.Logger
}

// Client calls a running webtile-focus daemon over Unix socket or HTTP TCP. It implements
// engine.Backend and is safe for concurrent use.
type Client struct {
	http      *http.Client
	transport *http.Transport
	baseURL   string
	authToken string
}

var _ engine.Backend = (*Client)(nil)

// NewClient constructs a Client from opts. Either SocketPath or an absolute BaseURL is required.
func NewClient(opts ClientOptions) (*Client, error) {
	c := &Client{authToken: opts.AuthToken}
	switch {
	case opts.SocketPath != "":
		c.baseURL = "http://" + unixHost
		c.transport = newClientTransport(unixDialer(opts.SocketPath))
	case opts.BaseURL != "":
		base, err := parseBaseURL(opts.BaseURL)
		if err != nil {
			return nil, err
		}
		c.baseURL = base
		c.transport = newClientTransport(tcpDialer)
	default:
		return nil, errors.New("daemon: client requires a socket path or base URL")
	}
	c.http = &http.Client{
		Transport:     c.transport,
		CheckRedirect: noRedirect,
	}
	return c, nil
}

// NewClientFromEndpoint constructs a Client targeting ep.
func NewClientFromEndpoint(ep Endpoint, authToken string, logger *slog.Logger) (*Client, error) {
	return NewClient(ClientOptions{
		SocketPath: ep.SocketPath,
		BaseURL:    ep.BaseURL,
		AuthToken:  authToken,
		Logger:     logger,
	})
}

// Close releases idle connections held by the client transport.
func (c *Client) Close() {
	if c != nil && c.transport != nil {
		c.transport.CloseIdleConnections()
	}
}

// Health calls GET /healthz and returns the daemon health document.
func (c *Client) Health(ctx context.Context) (*HealthResponse, error) {
	var out HealthResponse
	if err := c.do(ctx, http.MethodGet, healthzPath, nil, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Shutdown calls POST /v1/shutdown to trigger graceful daemon shutdown.
func (c *Client) Shutdown(ctx context.Context) error {
	var out ShutdownResponse
	return c.do(ctx, http.MethodPost, shutdownPath, []byte("{}"), &out)
}

// Diagnostics runs compiler/LSP diagnostics on the daemon.
func (c *Client) Diagnostics(ctx context.Context, req engine.DiagnosticsRequest) (*engine.DiagnosticsResult, error) {
	var out engine.DiagnosticsResult
	if err := c.post(ctx, diagnosticsPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Definition resolves symbol definitions on the daemon.
func (c *Client) Definition(ctx context.Context, req engine.LocationRequest) (*engine.LocationsResult, error) {
	var out engine.LocationsResult
	if err := c.post(ctx, definitionPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// References finds workspace references on the daemon.
func (c *Client) References(ctx context.Context, req engine.ReferencesRequest) (*engine.LocationsResult, error) {
	var out engine.LocationsResult
	if err := c.post(ctx, referencesPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Hover fetches hover type/documentation info on the daemon.
func (c *Client) Hover(ctx context.Context, req engine.LocationRequest) (*engine.HoverResult, error) {
	var out engine.HoverResult
	if err := c.post(ctx, hoverPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// Symbols queries document or workspace symbols on the daemon.
func (c *Client) Symbols(ctx context.Context, req engine.SymbolsRequest) (*engine.SymbolsResult, error) {
	var out engine.SymbolsResult
	if err := c.post(ctx, symbolsPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// WorkspaceStatus inspects active language servers and workspace trust on the daemon.
func (c *Client) WorkspaceStatus(ctx context.Context, req engine.StatusRequest) (*engine.StatusResult, error) {
	var out engine.StatusResult
	if err := c.post(ctx, statusPath, req, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) post(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return fmt.Errorf("daemon client: encode request for %s: %w", path, err)
	}
	return c.do(ctx, http.MethodPost, path, body, out)
}

func (c *Client) do(ctx context.Context, method, path string, body []byte, out any) error {
	var payload io.Reader
	if body != nil {
		payload = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, payload)
	if err != nil {
		return fmt.Errorf("daemon client: build request for %s: %w", path, err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.authToken != "" {
		req.Header.Set("Authorization", "Bearer "+c.authToken)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		return c.transportFailure(ctx, path, err)
	}
	defer func() { _ = resp.Body.Close() }()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return c.transportFailure(ctx, path, err)
	}
	if int64(len(data)) > maxResponseBytes {
		return ferr.New(ferr.CodeInternal, "daemon response exceeds client size limit")
	}
	if resp.StatusCode < http.StatusOK || resp.StatusCode > 299 {
		return statusError(resp.StatusCode, data)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return ferr.Wrap(ferr.CodeInternal, "daemon returned invalid JSON", err)
	}
	return nil
}

func (c *Client) transportFailure(ctx context.Context, path string, err error) error {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return fmt.Errorf("daemon client: %s: %w", path, ctxErr)
	}
	fe := ferr.Wrap(ferr.CodeDaemonUnavailable, "daemon unreachable", err)
	if isDialFailure(err) {
		return &unreachableError{fe: fe}
	}
	return fe
}

func statusError(status int, body []byte) error {
	var answer ErrorResponse
	if err := json.Unmarshal(body, &answer); err != nil || !knownCodes[ferr.Code(answer.Code)] {
		return ferr.New(ferr.CodeInternal, fmt.Sprintf("daemon answered HTTP %d", status))
	}
	return ferr.New(ferr.Code(answer.Code), answer.Error)
}

func isDialFailure(err error) bool {
	opErr, ok := errors.AsType[*net.OpError](err)
	return ok && opErr.Op == "dial"
}

type unreachableError struct {
	fe *ferr.Error
}

func (e *unreachableError) Error() string {
	return e.fe.Error()
}

func (e *unreachableError) Unwrap() []error {
	return []error{e.fe, ErrDaemonUnreachable}
}

func noRedirect(*http.Request, []*http.Request) error {
	return http.ErrUseLastResponse
}

func newClientTransport(dial func(ctx context.Context, network, address string) (net.Conn, error)) *http.Transport {
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Transport{
		DialContext:         dial,
		MaxIdleConns:        maxIdleConns,
		MaxIdleConnsPerHost: maxIdleConns,
		IdleConnTimeout:     idleConnTimeout,
		Protocols:           &protocols,
	}
}

func unixDialer(path string) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, _, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: dialTimeout}
		return d.DialContext(ctx, "unix", path)
	}
}

func tcpDialer(ctx context.Context, network, address string) (net.Conn, error) {
	d := net.Dialer{Timeout: dialTimeout}
	return d.DialContext(ctx, network, address)
}

func parseBaseURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", fmt.Errorf("daemon: base URL %q must be an absolute URL such as http://127.0.0.1:4243", raw)
	}
	return strings.TrimSuffix(raw, "/"), nil
}
