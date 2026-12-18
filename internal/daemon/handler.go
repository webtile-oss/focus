package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/webtile-oss/focus/internal/brand"
	"github.com/webtile-oss/focus/internal/engine"
	"github.com/webtile-oss/focus/internal/ferr"
)

const (
	healthzPath     = "/healthz"
	diagnosticsPath = "/v1/diagnostics"
	definitionPath  = "/v1/definition"
	referencesPath  = "/v1/references"
	hoverPath       = "/v1/hover"
	symbolsPath     = "/v1/symbols"
	statusPath      = "/v1/status"
	shutdownPath    = "/v1/shutdown"
	mcpPath         = "/mcp"

	forbiddenHostCode = "FORBIDDEN_HOST"
	bodyTooLargeCode  = "BODY_TOO_LARGE"
	internalErrMsg    = "internal error"

	requestGrace         = 10 * time.Second
	maxRequestDeadline   = 5 * time.Minute
	responseWriteTimeout = 30 * time.Second
	maxFieldNameBytes    = 64
)

// fieldNamePattern matches safe JSON field names that may be echoed in INVALID_REQUEST errors.
var fieldNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

// maxBodyBytes caps the JSON or MCP POST request body size (4 MiB). Variable for tests.
var maxBodyBytes int64 = 4 << 20

// bodyReadTimeout bounds reading an accepted request body before handing it to the backend. Variable for tests.
var bodyReadTimeout = 30 * time.Second

// loopbackHosts are always permitted by Host header validation on TCP listeners.
var loopbackHosts = []string{"127.0.0.1", "::1", "localhost"}

// HealthResponse is the JSON body returned by GET /healthz.
type HealthResponse struct {
	OK       bool   `json:"ok"`
	Service  string `json:"service"`
	Version  string `json:"version"`
	UptimeMs int64  `json:"uptimeMs"`
}

// ShutdownResponse is the JSON body returned by POST /v1/shutdown.
type ShutdownResponse struct {
	OK           bool `json:"ok"`
	ShuttingDown bool `json:"shuttingDown"`
}

// ErrorResponse is the JSON body returned for every failed daemon HTTP request.
type ErrorResponse struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Error   string `json:"error"`
}

// StatusForCode maps a typed ferr.Code to its HTTP status code.
func StatusForCode(code ferr.Code) int {
	switch code {
	case ferr.CodeInvalidRequest:
		return http.StatusBadRequest
	case ferr.CodeUnauthorized:
		return http.StatusUnauthorized
	case ferr.CodeWorkspaceUntrusted:
		return http.StatusForbidden
	case ferr.CodeNotFound, ferr.CodeSymbolNotFound:
		return http.StatusNotFound
	case ferr.CodeLSPProtocol:
		return http.StatusBadGateway
	case ferr.CodeServerUnavailable, ferr.CodeDaemonUnavailable:
		return http.StatusServiceUnavailable
	case ferr.CodeTimeout:
		return http.StatusGatewayTimeout
	default:
		return http.StatusInternalServerError
	}
}

type handlerConfig struct {
	backend      engine.Backend
	version      string
	startedAt    time.Time
	mcp          http.Handler
	logger       *slog.Logger
	authToken    string
	requireAuth  bool
	checkHost    bool
	allowedHosts []string
	onShutdown   func()
}

type apiHandler struct {
	backend    engine.Backend
	version    string
	startedAt  time.Time
	mcp        http.Handler
	logger     *slog.Logger
	onShutdown func()
	routes     map[string]route
}

type route struct {
	method string
	serve  http.HandlerFunc
}

func newAPIHandler(cfg handlerConfig) http.Handler {
	h := &apiHandler{
		backend:    cfg.backend,
		version:    cfg.version,
		startedAt:  cfg.startedAt,
		mcp:        cfg.mcp,
		logger:     cfg.logger,
		onShutdown: cfg.onShutdown,
	}
	if h.logger == nil {
		h.logger = slog.Default()
	}
	h.routes = map[string]route{
		healthzPath:     {method: http.MethodGet, serve: h.healthz},
		diagnosticsPath: {method: http.MethodPost, serve: h.diagnostics},
		definitionPath:  {method: http.MethodPost, serve: h.definition},
		referencesPath:  {method: http.MethodPost, serve: h.references},
		hoverPath:       {method: http.MethodPost, serve: h.hover},
		symbolsPath:     {method: http.MethodPost, serve: h.symbols},
		statusPath:      {method: http.MethodPost, serve: h.status},
		shutdownPath:    {method: http.MethodPost, serve: h.shutdown},
	}

	var next http.Handler = h
	if cfg.requireAuth {
		next = h.requireBearer(cfg.authToken, next)
	}
	if cfg.checkHost {
		next = h.checkHost(allowedHostSet(cfg.allowedHosts), next)
	}
	return h.recoverPanics(next)
}

func (h *apiHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == mcpPath {
		h.serveMCP(w, r)
		return
	}
	rt, ok := h.routes[r.URL.Path]
	switch {
	case !ok:
		h.refuseUnread(w, r, http.StatusNotFound, string(ferr.CodeInvalidRequest), "no such route")
	case r.Method != rt.method:
		w.Header().Set("Allow", rt.method)
		h.refuseUnread(w, r, http.StatusMethodNotAllowed, string(ferr.CodeInvalidRequest), "method not allowed")
	case rt.method == http.MethodGet:
		closeUnreadBody(w, r)
		rt.serve(w, r)
	default:
		rt.serve(w, r)
	}
}

func (h *apiHandler) healthz(w http.ResponseWriter, r *http.Request) {
	h.writeJSON(w, r, http.StatusOK, HealthResponse{
		OK:       true,
		Service:  brand.BinaryName,
		Version:  h.version,
		UptimeMs: max(time.Since(h.startedAt).Milliseconds(), 0),
	})
}

func (h *apiHandler) diagnostics(w http.ResponseWriter, r *http.Request) {
	var req engine.DiagnosticsRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	ctx, cancel := withOptionalDeadline(r.Context(), req.TimeoutMs)
	defer cancel()
	res, err := h.backend.Diagnostics(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil diagnostics result"))
		return
	}
	out := *res
	out.Normalize()
	h.writeJSON(w, r, http.StatusOK, &out)
}

func (h *apiHandler) definition(w http.ResponseWriter, r *http.Request) {
	var req engine.LocationRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	ctx, cancel := withOptionalDeadline(r.Context(), req.TimeoutMs)
	defer cancel()
	res, err := h.backend.Definition(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil definition result"))
		return
	}
	out := *res
	out.Normalize()
	h.writeJSON(w, r, http.StatusOK, &out)
}

func (h *apiHandler) references(w http.ResponseWriter, r *http.Request) {
	var req engine.ReferencesRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	ctx, cancel := withOptionalDeadline(r.Context(), req.TimeoutMs)
	defer cancel()
	res, err := h.backend.References(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil references result"))
		return
	}
	out := *res
	out.Normalize()
	h.writeJSON(w, r, http.StatusOK, &out)
}

func (h *apiHandler) hover(w http.ResponseWriter, r *http.Request) {
	var req engine.LocationRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	ctx, cancel := withOptionalDeadline(r.Context(), req.TimeoutMs)
	defer cancel()
	res, err := h.backend.Hover(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil hover result"))
		return
	}
	h.writeJSON(w, r, http.StatusOK, res)
}

func (h *apiHandler) symbols(w http.ResponseWriter, r *http.Request) {
	var req engine.SymbolsRequest
	if !h.readJSON(w, r, &req) {
		return
	}
	ctx, cancel := withOptionalDeadline(r.Context(), req.TimeoutMs)
	defer cancel()
	res, err := h.backend.Symbols(ctx, req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil symbols result"))
		return
	}
	out := *res
	out.Normalize()
	h.writeJSON(w, r, http.StatusOK, &out)
}

func (h *apiHandler) status(w http.ResponseWriter, r *http.Request) {
	var req engine.StatusRequest
	if r.ContentLength != 0 {
		if !h.readJSON(w, r, &req) {
			return
		}
	}
	res, err := h.backend.WorkspaceStatus(r.Context(), req)
	if err != nil {
		h.fail(w, r, err)
		return
	}
	if res == nil {
		h.fail(w, r, errors.New("daemon: backend returned nil workspace status result"))
		return
	}
	out := *res
	out.Daemon = true
	out.Normalize()
	h.writeJSON(w, r, http.StatusOK, &out)
}

func (h *apiHandler) shutdown(w http.ResponseWriter, r *http.Request) {
	if !isJSONMediaType(r.Header.Get("Content-Type")) {
		h.refuseUnread(w, r, http.StatusUnsupportedMediaType, string(ferr.CodeInvalidRequest),
			"Content-Type must be application/json")
		return
	}
	closeUnreadBody(w, r)
	h.writeJSON(w, r, http.StatusOK, ShutdownResponse{OK: true, ShuttingDown: true})
	if flusher, ok := w.(http.Flusher); ok {
		flusher.Flush()
	}
	if h.onShutdown != nil {
		h.onShutdown()
	}
}

func (h *apiHandler) serveMCP(w http.ResponseWriter, r *http.Request) {
	if h.mcp == nil {
		h.refuseUnread(w, r, http.StatusNotFound, string(ferr.CodeInvalidRequest), "no such route")
		return
	}
	if r.Method != http.MethodPost {
		closeUnreadBody(w, r)
		h.mcp.ServeHTTP(w, r)
		return
	}
	var data []byte
	if !h.readBody(w, r, func(body io.Reader) error {
		var err error
		if data, err = io.ReadAll(body); err != nil {
			return decodeError(err)
		}
		return nil
	}) {
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	r.ContentLength = int64(len(data))
	h.mcp.ServeHTTP(w, r)
}

func (h *apiHandler) recoverPanics(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer h.answerPanic(w, r)
		next.ServeHTTP(w, r)
	})
}

func (h *apiHandler) answerPanic(w http.ResponseWriter, r *http.Request) {
	v := recover()
	if v == nil {
		return
	}
	h.logger.ErrorContext(r.Context(), "panic serving daemon request",
		"path", r.URL.Path, "panic", v, "stack", string(debug.Stack()))
	h.writeError(w, r, http.StatusInternalServerError, string(ferr.CodeInternal), internalErrMsg)
}

func (h *apiHandler) checkHost(allowed map[string]bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name, ok := hostName(r.Host)
		if !ok || !allowed[name] {
			h.refuseUnread(w, r, http.StatusForbidden, forbiddenHostCode, "host is not allowed on this listener")
			return
		}
		if origin := r.Header.Get("Origin"); origin != "" && !originAllowed(origin, allowed) {
			h.refuseUnread(w, r, http.StatusForbidden, forbiddenHostCode, "origin is not allowed on this listener")
			return
		}
		next.ServeHTTP(w, r)
	})
}

func originAllowed(origin string, allowed map[string]bool) bool {
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	name, ok := hostName(u.Host)
	return ok && allowed[name]
}

func (h *apiHandler) requireBearer(token string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isHealthz(r) || bearerMatches(r.Header.Get("Authorization"), token) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("WWW-Authenticate", "Bearer")
		h.refuseUnread(w, r, http.StatusUnauthorized, string(ferr.CodeUnauthorized), "missing or invalid bearer token")
	})
}

func isHealthz(r *http.Request) bool {
	return r.Method == http.MethodGet && r.URL.Path == healthzPath
}

func allowedHostSet(extra []string) map[string]bool {
	allowed := make(map[string]bool, len(loopbackHosts)+len(extra))
	for _, host := range loopbackHosts {
		allowed[host] = true
	}
	for _, host := range extra {
		if name, ok := hostName(strings.TrimSpace(host)); ok {
			allowed[name] = true
		}
	}
	return allowed
}

func hostName(hostport string) (string, bool) {
	if host, _, err := net.SplitHostPort(hostport); err == nil {
		if host == "" {
			return "", false
		}
		return strings.ToLower(host), true
	}
	if strings.HasPrefix(hostport, "[") && strings.HasSuffix(hostport, "]") {
		inner := hostport[1 : len(hostport)-1]
		if inner == "" {
			return "", false
		}
		return strings.ToLower(inner), true
	}
	if hostport == "" || strings.Contains(hostport, ":") {
		return "", false
	}
	return strings.ToLower(hostport), true
}

func bearerMatches(authorization, token string) bool {
	scheme, rest, ok := strings.Cut(strings.TrimSpace(authorization), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	return tokensEqual(strings.TrimLeft(rest, " "), token)
}

func tokensEqual(presented, expected string) bool {
	if expected == "" {
		return false
	}
	presentedSum := sha256.Sum256([]byte(presented))
	expectedSum := sha256.Sum256([]byte(expected))
	return subtle.ConstantTimeCompare(presentedSum[:], expectedSum[:]) == 1
}

type bodyTooLargeError struct{}

func (bodyTooLargeError) Error() string { return "request body exceeds maximum size" }

func (h *apiHandler) readJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	if !isJSONMediaType(r.Header.Get("Content-Type")) {
		h.refuseUnread(w, r, http.StatusUnsupportedMediaType, string(ferr.CodeInvalidRequest),
			"Content-Type must be application/json")
		return false
	}
	return h.readBody(w, r, func(body io.Reader) error { return decodeJSON(body, dst) })
}

func (h *apiHandler) readBody(w http.ResponseWriter, r *http.Request, read func(body io.Reader) error) bool {
	rc := http.NewResponseController(w)
	if err := rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("set body read deadline: %w", err))
		return false
	}
	if err := read(http.MaxBytesReader(w, r.Body, maxBodyBytes)); err != nil {
		w.Header().Set("Connection", "close")
		if tooLarge, ok := errors.AsType[bodyTooLargeError](err); ok {
			h.writeError(w, r, http.StatusRequestEntityTooLarge, bodyTooLargeCode, tooLarge.Error())
			return false
		}
		if fe, ok := errors.AsType[*ferr.Error](err); errors.Is(err, os.ErrDeadlineExceeded) && ok {
			h.writeError(w, r, StatusForCode(fe.Code), string(fe.Code), fe.Message)
			return false
		}
		h.fail(w, r, err)
		return false
	}
	if err := rc.SetReadDeadline(time.Time{}); err != nil && !errors.Is(err, http.ErrNotSupported) {
		h.fail(w, r, fmt.Errorf("clear body read deadline: %w", err))
		return false
	}
	return true
}

func isJSONMediaType(contentType string) bool {
	mediaType, params, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return false
	}
	charset, hasCharset := params["charset"]
	return !hasCharset || strings.EqualFold(charset, "utf-8")
}

func decodeJSON(body io.Reader, dst any) error {
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeError(err)
	}
	var extra json.RawMessage
	switch err := dec.Decode(&extra); {
	case errors.Is(err, io.EOF):
		return nil
	case err == nil:
		return ferr.New(ferr.CodeInvalidRequest, "request body must contain exactly one JSON value")
	default:
		return decodeError(err)
	}
}

func decodeError(err error) error {
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return bodyTooLargeError{}
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		return ferr.Wrap(ferr.CodeInvalidRequest, "request body timed out", err)
	}
	if errors.Is(err, io.EOF) {
		return ferr.New(ferr.CodeInvalidRequest, "request body must contain a JSON object")
	}
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		if typeErr.Field == "" {
			return ferr.New(ferr.CodeInvalidRequest, "request body has the wrong JSON type")
		}
		if !echoableFieldName(typeErr.Field) {
			return ferr.New(ferr.CodeInvalidRequest, "a field has the wrong JSON type")
		}
		return ferr.New(ferr.CodeInvalidRequest, "field "+typeErr.Field+" has the wrong JSON type")
	}
	if rest, ok := strings.CutPrefix(err.Error(), "json: unknown field "); ok {
		if name, unquoteErr := strconv.Unquote(rest); unquoteErr == nil && echoableFieldName(name) {
			return ferr.New(ferr.CodeInvalidRequest, "unknown field "+name)
		}
		return ferr.New(ferr.CodeInvalidRequest, "unknown field")
	}
	return ferr.New(ferr.CodeInvalidRequest, "request body is not valid JSON")
}

func echoableFieldName(name string) bool {
	return len(name) <= maxFieldNameBytes && fieldNamePattern.MatchString(name)
}

func (h *apiHandler) fail(w http.ResponseWriter, r *http.Request, err error) {
	if r.Context().Err() != nil {
		h.logger.DebugContext(r.Context(), "daemon request canceled by client", "path", r.URL.Path, "error", err)
		return
	}
	fe, ok := errors.AsType[*ferr.Error](err)
	if !ok {
		h.logger.ErrorContext(r.Context(), "daemon request failed", "path", r.URL.Path, "error", err)
		h.writeError(w, r, http.StatusInternalServerError, string(ferr.CodeInternal), internalErrMsg)
		return
	}
	if fe.Code == ferr.CodeInternal {
		h.logger.ErrorContext(r.Context(), "daemon request internal error", "path", r.URL.Path, "error", err)
		h.writeError(w, r, http.StatusInternalServerError, string(ferr.CodeInternal), internalErrMsg)
		return
	}
	h.writeError(w, r, StatusForCode(fe.Code), string(fe.Code), fe.Message)
}

func (h *apiHandler) refuseUnread(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	closeUnreadBody(w, r)
	h.writeError(w, r, status, code, msg)
}

// drainReadDeadline bounds how long drainUnreadBody waits for the rest of a request body after the handler
// returns. drainLimit bounds how many bytes it reads.
const (
	drainReadDeadline = 250 * time.Millisecond
	drainLimit        = 1 << 20
)

// drainBody records whether the handler read its request body at all, and whether it read it to EOF.
type drainBody struct {
	io.ReadCloser
	read   bool
	sawEOF bool
}

func (b *drainBody) Read(p []byte) (int, error) {
	b.read = true
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.sawEOF = true
	}
	return n, err
}

// drainUnreadBody wraps h so that a request body the handler did not read to EOF is drained after the handler
// returns, and the response is written only after the drain. Go's server closes a connection that carries
// "Connection: close" with unread bytes in its receive buffer, and the kernel then resets the connection. Windows
// discards a response that is already buffered when a reset arrives, so refused requests (415, 403, 413) reach
// the client as connection resets. The drain reads at most drainLimit bytes and waits at most drainReadDeadline
// for them. A body larger than drainLimit, or one still arriving after drainReadDeadline, can still end in a
// reset, so the client may see the reset instead of the response.
//
// A request with "Expect: 100-continue" whose body the handler never read is not drained: the client has not
// sent that body yet, and reading it would make net/http send "100 Continue" and invite the upload. Such a
// request is answered at once.
func drainUnreadBody(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody {
			h.ServeHTTP(w, r)
			return
		}
		body := &drainBody{ReadCloser: r.Body}
		r.Body = body
		h.ServeHTTP(w, r)
		if body.sawEOF || (!body.read && expectsContinue(r)) {
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(drainReadDeadline))
		_, _ = io.Copy(io.Discard, io.LimitReader(body, drainLimit))
		_ = rc.SetReadDeadline(time.Time{})
	})
}

// expectsContinue reports whether r carries "Expect: 100-continue".
func expectsContinue(r *http.Request) bool {
	for _, v := range r.Header.Values("Expect") {
		for token := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "100-continue") {
				return true
			}
		}
	}
	return false
}

func closeUnreadBody(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength == 0 {
		return
	}
	w.Header().Set("Connection", "close")
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(bodyReadTimeout))
}

func (h *apiHandler) writeError(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	h.writeJSON(w, r, status, ErrorResponse{Success: false, Code: code, Error: msg})
}

func (h *apiHandler) writeJSON(w http.ResponseWriter, r *http.Request, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetWriteDeadline(time.Now().Add(responseWriteTimeout))
	}
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		h.logger.DebugContext(r.Context(), "daemon response not written", "path", r.URL.Path, "error", err)
	}
}

func withOptionalDeadline(ctx context.Context, timeoutMs int) (context.Context, context.CancelFunc) {
	if timeoutMs <= 0 {
		return ctx, func() {}
	}
	maxMs := int(maxRequestDeadline / time.Millisecond)
	clamped := min(timeoutMs, maxMs)
	d := min(time.Duration(clamped)*time.Millisecond+requestGrace, maxRequestDeadline)
	return context.WithTimeout(ctx, d)
}
