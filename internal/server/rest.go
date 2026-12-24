package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"time"

	"strconv"

	"github.com/docker-secret-operator/dso/internal/agent"
	"github.com/docker-secret-operator/dso/internal/alert"
	"github.com/docker-secret-operator/dso/internal/audit"
	"github.com/docker-secret-operator/dso/internal/auth"
	"github.com/docker-secret-operator/dso/internal/notify"
	"github.com/docker-secret-operator/dso/internal/watcher"
	"github.com/docker-secret-operator/dso/internal/webuiauth"
	"github.com/docker-secret-operator/dso/pkg/config"
	"github.com/docker-secret-operator/dso/pkg/observability"
	"github.com/gorilla/websocket"
	"go.uber.org/zap"
)

// wsUpgrader builds the WebSocket upgrader. Its Origin check is the SAME
// predicate the CSRF gate uses (originAllowed: same-origin or a configured
// webui.allowed_origins entry, "null" and cross-site Sec-Fetch-Site rejected),
// applied here to every upgrade regardless of how it authenticated, so there
// is one origin policy for REST and WebSocket.
func (s *RESTServer) wsUpgrader() *websocket.Upgrader {
	return &websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		CheckOrigin:     s.originAllowed,
	}
}

type WebhookPayload struct {
	Provider   string `json:"provider"`
	SecretName string `json:"secret_name"`
	EventType  string `json:"event_type"`
	Timestamp  string `json:"timestamp"`
}

// RotationEngine is the smallest surface the REST layer needs from the managed
// rotation engine. *agent.TriggerEngine implements it; tests supply a fake. There
// is deliberately no other production implementation: the REST layer never
// rotates by any other means.
type RotationEngine interface {
	RotateSecretManually(ctx context.Context, secretName, actor string, onComplete func(error)) error
	HandleWebhook(providerName string, pCfg config.ProviderConfig, sec config.SecretMapping, timestamp string) error
}

var _ RotationEngine = (*agent.TriggerEngine)(nil)

// rotationEngine returns the configured engine, or false when none is usable:
// a nil interface and an interface holding a nil pointer (the typed-nil pitfall)
// are both "unavailable".
func (s *RESTServer) rotationEngine() (RotationEngine, bool) {
	e := s.TriggerEngine
	if e == nil {
		return nil, false
	}
	if v := reflect.ValueOf(e); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil, false
	}
	return e, true
}

// writeRotationUnavailable is the fail-closed answer of every rotation route when
// the managed engine is not available: HTTP 503 with a stable JSON body. Nothing
// was started, journalled or reloaded.
func writeRotationUnavailable(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusServiceUnavailable)
	_, _ = w.Write([]byte(`{"error":"rotation_engine_unavailable","message":"Rotation is unavailable: the managed rotation engine is not running on this agent"}` + "\n"))
}

// RESTServer handles administrative REST API requests
type RESTServer struct {
	gate  webuiauth.Gate // nil: the durable audit gate. Only tests of this package set it.
	Cache *agent.SecretCache
	// TriggerEngine is the managed rotation engine (production: the
	// *agent.TriggerEngine of `dso agent`). It is the ONLY way this server
	// executes a rotation. When it is nil (or a typed-nil pointer) every
	// rotation route fails closed with HTTP 503 (see rotationEngine); read-only
	// endpoints are unaffected.
	TriggerEngine RotationEngine
	Config        *config.Config
	Logger        *zap.Logger
	Hub           *Hub
	EventStore    *EventStore
	Auth          *auth.Authenticator
	// Reloader is optional. When non-nil, it backs GET /api/containers,
	// which lists the containers currently tracked in Reloader.Targets. A
	// nil Reloader (e.g. in older test constructions that predate this
	// field) makes that endpoint return an empty list rather than panic.
	Reloader *watcher.ReloaderController
	// WebUIAuth is optional. When non-nil, requests carrying a valid
	// dso_webui_session cookie are also accepted (in addition to a valid
	// DSO_AUTH_TOKEN bearer token). Neither mechanism weakens the other --
	// see internal/webuiauth's package doc.
	WebUIAuth *webuiauth.Manager
	// WebUI is optional. When non-nil, it serves the embedded WebUI static
	// assets (with SPA fallback) for any request whose path is neither
	// under /api nor exactly /health. It rides on this same listener --
	// there is no second HTTP server. Static assets are served without the
	// auth gate below (equivalent to any SPA's public shell); the app itself
	// enforces auth client-side, and every data-bearing endpoint stays
	// behind the /api prefix and the auth check.
	WebUI http.Handler
	// Alerts is optional (nil only in older test constructions that predate
	// this field). Backs GET /api/alerts -- see internal/alert.Evaluator.
	Alerts *alert.Evaluator
	// RecoveryStateDir is the agent state directory whose rotations.json backs
	// the read-only GET /api/recovery. Empty means recoveryview.DefaultStateDir.
	RecoveryStateDir string

	// journal rate-limits the journal read behind the public /readyz.
	journal journalProbe

	// AllowedOrigins are extra browser origins accepted by the CSRF origin
	// check (webui.allowed_origins). Same-origin is always accepted.
	AllowedOrigins []string
	// HostGuard, when non-nil, rejects /api requests whose Host header is
	// neither loopback nor explicitly allowed (DNS-rebinding defense). It is
	// installed by StartRESTServer; nil (the zero value) disables the check.
	HostGuard *hostGuard

	// allowAnonymous is the only way a request with no valid credential can be
	// authenticated as authOpen (legacy open mode: no token, no WebUI). Its
	// zero value is false, so a RESTServer built any way other than through
	// the explicit opt-in -- including a bare RESTServer{} literal -- rejects
	// anonymous requests to protected routes (F-E1, structural fail closed).
	// In production it is set only by enforceCredentialPolicy, and only when
	// DSO_ALLOW_UNAUTHENTICATED_LOOPBACK is set on a legacy-open wiring.
	allowAnonymous bool

	// rotationBaseCtx is the lifetime manual rotations run under: StartRESTServer
	// sets it to the daemon context, so shutting the agent down cancels them.
	// nil (struct-literal servers in tests) means context.Background().
	rotationBaseCtx context.Context

	// webhookGuard holds replay state and the restart floor for signed
	// webhooks. StartRESTServer creates it via initWebhookGuard before the
	// listener starts; struct-literal servers (tests) get a lazy fallback.
	webhookGuard *replayGuard
	webhookOnce  sync.Once
	// legacyWarned limits the per-request legacy-webhook deprecation warning to
	// once per server; the startup warning is the primary notice.
	legacyWarned sync.Once
}

// baselineCSP is the policy on every response that is not an embedded HTML
// document (API JSON, errors, static assets): nothing may load or frame it.
// Embedded HTML documents override it with their own policy (internal/webui).
const baselineCSP = "default-src 'none'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// hstsValue is deliberately conservative: one year, no includeSubDomains, no
// preload (those are domain-wide commitments an operator must opt into).
const hstsValue = "max-age=31536000"

// secureHeaders wraps a handler and adds security response headers to every
// reply. HSTS is added only when the connection itself is TLS.
func secureHeaders(next http.Handler) http.Handler {
	return secureHeadersFor(func(r *http.Request) bool { return r.TLS != nil }, next)
}

// secureHeadersFor is secureHeaders with an explicit "is this request verifiably
// HTTPS" predicate (see RESTServer.requestIsHTTPS).
func secureHeadersFor(isHTTPS func(*http.Request) bool, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Cache-Control", "no-store")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=(), payment=(), usb=(), interest-cohort=()")
		h.Set("Content-Security-Policy", baselineCSP)
		if isHTTPS != nil && isHTTPS(r) {
			h.Set("Strict-Transport-Security", hstsValue)
		}
		next.ServeHTTP(w, r)
	})
}

// requestIsHTTPS reports whether r arrived over verifiable HTTPS: a TLS
// connection to this listener, or a request from a configured
// webui.trusted_proxies peer whose (proxy-appended, i.e. last)
// X-Forwarded-Proto is "https". An untrusted peer's X-Forwarded-Proto is
// ignored, so a client cannot make a plain-HTTP endpoint advertise HSTS.
func (s *RESTServer) requestIsHTTPS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if s.WebUIAuth == nil || !s.WebUIAuth.PeerIsTrustedProxy(r) {
		return false
	}
	vals := strings.Split(strings.Join(r.Header.Values("X-Forwarded-Proto"), ","), ",")
	return strings.EqualFold(strings.TrimSpace(vals[len(vals)-1]), "https")
}

// newRESTHTTPServer builds the http.Server with the request-size and timeout
// boundaries (slowloris, slow body, idle keep-alive, oversized headers).
// Hijacked WebSocket connections are exempt from these deadlines by net/http
// and are bounded by the hub's own read limit and ping/pong deadlines.
func newRESTHTTPServer(addr string, h http.Handler) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadTimeout:       15 * time.Second,
		ReadHeaderTimeout: 10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10, // 64 KB (was 1 MB); cookies/headers are far smaller
	}
}

// maxRequestBodyBytes caps incoming request bodies to prevent memory exhaustion.
// WebSocket upgrade requests carry no body so they are exempt.
const maxRequestBodyBytes = 64 * 1024 // 64 KB

func (s *RESTServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/api/events/ws" { // the event stream reports no audit event and never ends by itself
		ctx, producingDone := audit.Producing(r.Context())
		defer producingDone()
		r = r.WithContext(ctx)
	}
	// WebUI static assets: anything that isn't under /api and isn't /health
	// is delegated to the embedded static/SPA-fallback handler, before the
	// API auth gate below. The prefix check is deliberately "/api" (not
	// "/api/") so this can never be fooled by an /api-prefixed but
	// non-slash-separated path; every real API route below is registered
	// under "/api/..." so the two spaces are disjoint by construction. This
	// means an unknown path like /api/does-not-exist always falls through
	// to the switch below (and its default 404), never to the SPA handler.
	if s.WebUI != nil && r.URL.Path != "/health" && r.URL.Path != "/readyz" && !strings.HasPrefix(r.URL.Path, "/api") {
		s.WebUI.ServeHTTP(w, r)
		return
	}

	// Cap request body size on all non-WebSocket endpoints to prevent OOM via
	// large payloads. A 64 KB limit is generous for any legitimate DSO payload.
	if r.URL.Path != "/api/events/ws" {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	}

	// DNS-rebinding defense (see hostGuard). /health is exempt so container
	// health checks addressing the service by name keep working.
	if s.HostGuard != nil && r.URL.Path != "/health" && r.URL.Path != "/readyz" && !s.HostGuard.allows(r.Host) {
		http.Error(w, "Forbidden: unrecognized Host header", http.StatusForbidden)
		return
	}

	// Public endpoints that don't require the global credential.
	publicPaths := map[string]bool{
		"/health":          true,
		"/readyz":          true,
		"/api/auth/login":  true,
		"/api/auth/logout": true,
	}
	// NOTE: /api/auth/session is intentionally NOT in publicPaths -- its whole
	// purpose is to report whether the caller's session cookie is valid, so it
	// must go through the same gate as any other protected route.

	// The webhook (POST only) authenticates itself with its own HMAC credential
	// in handleSecretUpdate -> authenticateWebhook, which is the sole handler
	// for this method+path and rejects every request lacking a valid
	// credential. It must not also require DSO_AUTH_TOKEN: the two credentials
	// belong to different parties. Any other method on this path (e.g. the GET
	// that falls through to the events list) still goes through the global gate.
	isWebhook := r.Method == http.MethodPost && r.URL.Path == webhookPath

	method := authNone
	if !publicPaths[r.URL.Path] && !isWebhook {
		var sess *webuiauth.Session
		method, sess = s.authenticate(r)
		if method == authNone {
			observability.RESTAuthFailuresTotal.WithLabelValues("unauthenticated").Inc()
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		if method == authSession && !webuiauth.IsBackground(r) {
			// Keep the browser cookie lifetime in step with the server-side
			// idle timer and absolute cap.
			http.SetCookie(w, s.WebUIAuth.SessionCookie(sess))
		}
	}

	// CSRF: state-changing requests (and the WebSocket upgrade, which carries
	// the ambient cookie) that are not bearer-authenticated must come from an
	// allowed origin. Bearer-only clients are unaffected. The webhook is
	// authenticated by signature, not by an ambient credential.
	if !isWebhook && method != authBearer &&
		(isUnsafeMethod(r.Method) || r.URL.Path == "/api/events/ws") &&
		!s.originAllowed(r) {
		observability.RESTAuthFailuresTotal.WithLabelValues("cross_origin").Inc()
		http.Error(w, "Forbidden: cross-origin request rejected", http.StatusForbidden)
		return
	}

	if allow, ok := methodNotAllowed(r); ok {
		w.Header().Set("Allow", allow)
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	switch {
	case r.URL.Path == "/health":
		s.handleHealth(w, r)
	case r.URL.Path == "/readyz":
		s.handleReadyz(w, r)
	case r.URL.Path == "/api/auth/login" && r.Method == "POST":
		s.handleAuthLogin(w, r)
	case r.URL.Path == "/api/auth/logout" && r.Method == "POST":
		s.handleAuthLogout(w, r)
	case r.URL.Path == "/api/auth/session" && r.Method == "GET":
		s.handleAuthSession(w, r)
	case r.URL.Path == "/api/auth/policy":
		s.handleAuthPolicy(w, r)
	case r.URL.Path == "/api/discovery":
		s.handleDiscovery(w, r)
	case r.URL.Path == "/api/config/raw":
		s.handleConfigRaw(w, r)
	case strings.HasSuffix(r.URL.Path, "/rotate") && strings.HasPrefix(r.URL.Path, "/api/secrets/") && r.Method == http.MethodPost:
		s.handleSecretRotate(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/secrets"):
		s.handleListSecrets(w, r)
	case r.URL.Path == "/api/events/ws":
		s.handleEventWS(w, r)
	case r.URL.Path == "/api/events/secret-update" && r.Method == "POST":
		s.handleSecretUpdate(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/events"):
		s.handleEvents(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/logs"):
		s.handleLogs(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/containers"):
		s.handleContainers(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/delivery/"):
		s.handleDelivery(w, r)
	case r.URL.Path == "/api/recovery":
		s.handleRecovery(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/audit"):
		s.handleAudit(w, r)
	case r.URL.Path == "/api/sessions/revoke" && r.Method == "POST":
		s.handleSessionRevoke(w, r)
	case r.URL.Path == "/api/sessions/revoke-others" && r.Method == "POST":
		s.handleSessionsRevokeOthers(w, r)
	case r.URL.Path == "/api/sessions/emergency-revoke" && r.Method == "POST":
		s.handleEmergencyAccessRemoval(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/sessions"):
		s.handleSessionsList(w, r)
	case r.URL.Path == "/api/integrations/notifications/test" && r.Method == http.MethodPost:
		s.handleNotificationsTest(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/integrations"):
		s.handleIntegrations(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/drift"):
		s.handleDrift(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/analytics"):
		s.handleAnalytics(w, r)
	case strings.HasPrefix(r.URL.Path, "/api/alerts"):
		s.handleAlerts(w, r)
	default:
		http.NotFound(w, r)
	}
}

// methodNotAllowed enforces the HTTP method of every known API route centrally
// (the read handlers do not check the method themselves). It returns the Allow
// value and true when r.Method is not permitted. Unknown paths return false so
// they keep falling through to the 404 default. It runs after authentication
// and the CSRF gate, so an unauthenticated caller learns nothing from a 405.
func methodNotAllowed(r *http.Request) (string, bool) {
	p := r.URL.Path
	isRead := r.Method == http.MethodGet || r.Method == http.MethodHead
	switch {
	case p == "/api/auth/login", p == "/api/auth/logout":
		return "POST", r.Method != http.MethodPost
	case p == "/health", p == "/readyz", p == "/api/auth/session", p == "/api/auth/policy":
		return "GET, HEAD", !isRead
	case p == "/api/events/ws":
		return "GET", r.Method != http.MethodGet
	case p == webhookPath, p == "/api/sessions/revoke-others", p == "/api/sessions/revoke",
		p == "/api/sessions/emergency-revoke", p == "/api/integrations/notifications/test":
		// POST-only action; a safe-method request keeps its historical
		// fall-through to the parent list route, anything else is rejected.
		if r.Method == http.MethodPost || isRead {
			return "", false
		}
		return "GET, HEAD, POST", true
	case strings.HasPrefix(p, "/api/secrets/") && strings.HasSuffix(p, "/rotate"):
		if r.Method == http.MethodPost || isRead {
			return "", false
		}
		return "GET, HEAD, POST", true
	}
	for _, prefix := range []string{"/api/discovery", "/api/config/raw", "/api/secrets", "/api/events", "/api/logs",
		"/api/containers", "/api/recovery", "/api/delivery", "/api/audit", "/api/sessions", "/api/integrations", "/api/drift", "/api/analytics", "/api/alerts"} {
		if strings.HasPrefix(p, prefix) {
			return "GET, HEAD", !isRead
		}
	}
	return "", false
}

// authorized reports whether r carries acceptable credentials. See
// authenticate for the decision table; in particular, enabling the WebUI means
// an unset DSO_AUTH_TOKEN no longer makes the API open.
func (s *RESTServer) authorized(r *http.Request) bool {
	m, _ := s.authenticate(r)
	return m != authNone
}

// handleAuthLogin authenticates the single configured webui operator
// identity and, on success, sets an HttpOnly session cookie. The token is
// never returned in the JSON body -- only via the Set-Cookie header -- so
// browser JS can never read or store it (no localStorage token code).
func (s *RESTServer) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	var creds struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(r.Body).Decode(&creds); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid Payload", http.StatusBadRequest)
		return
	}

	login, err := s.WebUIAuth.LoginFromRequest(r, creds.Username, creds.Password, s.loginGate())
	switch {
	case errors.Is(err, webuiauth.ErrTooManyLoginAttempts):
		observability.RESTLoginAttemptsTotal.WithLabelValues("rate_limited").Inc()
		if g, ok := s.loginGate().(interface{ Throttled() }); ok {
			g.Throttled() // bounded, nonblocking telemetry; the refusal does not depend on it
		}
		http.Error(w, "Too Many Requests", http.StatusTooManyRequests)
		return
	case errors.Is(err, webuiauth.ErrInvalidCredentials): // the gate recorded it as bounded telemetry
		observability.RESTLoginAttemptsTotal.WithLabelValues("failure").Inc()
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	case err != nil:
		observability.RESTLoginAttemptsTotal.WithLabelValues("unavailable").Inc()
		writeAuthUnavailable(w)
		return
	}
	observability.RESTLoginAttemptsTotal.WithLabelValues("success").Inc()

	http.SetCookie(w, s.WebUIAuth.SessionCookie(login.Session))
	w.Header().Set("Content-Type", "application/json")
	// A failed write or flush means the client does not hold the token: the session is revoked.
	_, werr := w.Write([]byte(`{"status":"ok"}`))
	if werr == nil {
		if ferr := http.NewResponseController(w).Flush(); ferr != nil && !errors.Is(ferr, http.ErrNotSupported) {
			werr = ferr
		}
	}
	if werr != nil {
		login.ResponseFailed()
	}
}

func (s *RESTServer) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	// Attribute only a logout that ends a real session; an anonymous call to
	// this public endpoint is not an operator action and is not recorded.
	if actor := s.actorFromContext(r); actor.Authenticated {
		audit.Log(r.Context(), auditAuthLogoutEvent, actor.Name, "", "", "", "success")
	}
	s.WebUIAuth.Logout(webuiauth.TokenFromRequest(r))
	http.SetCookie(w, s.WebUIAuth.ExpiredCookie())
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleAuthSession reports whether the request's session cookie currently
// validates. It is the only client-visible signal of auth state -- the
// frontend has no token to inspect locally (handleAuthLogin never returns one
// in the body), so it must ask the server. No user profile data is returned;
// DSO's webui is a single-operator model, so "authenticated" is all the
// frontend needs to decide what to render.
func (s *RESTServer) handleAuthSession(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	sess, err := s.WebUIAuth.ValidateRequest(r)
	if err != nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"authenticated": true,
		"username":      sess.Username,
	}); err != nil {
		s.Logger.Error("Failed to encode session response", zap.Error(err))
	}
}

// handleDiscovery reports which optional feature areas are enabled so the
// WebUI can decide what to render, without exposing secret values or raw
// config.
func (s *RESTServer) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	webhookEnabled := false
	secretCount := 0
	if s.Config != nil {
		webhookEnabled = s.Config.Agent.Watch.Webhook.Enabled
		secretCount = len(s.Config.Secrets)
	}

	resp := map[string]interface{}{
		"webui_enabled":   s.WebUIAuth != nil,
		"webhook_enabled": webhookEnabled,
		"secret_count":    secretCount,
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.Logger.Error("Failed to encode discovery response", zap.Error(err))
	}
}

// handleConfigRaw returns a read-only, secret-redacted view of the loaded
// configuration. Provider credentials and any secret values are never
// present in *config.Config (they are fetched at rotation time, not stored),
// but we still explicitly avoid dumping s.Config.Providers verbatim in case
// a provider config later grows a credential field -- only the metadata the
// WebUI's read-only configuration view needs is surfaced.
func (s *RESTServer) handleConfigRaw(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	if s.Config == nil {
		_, _ = w.Write([]byte("{}"))
		return
	}

	type secretView struct {
		Name     string `json:"name"`
		Provider string `json:"provider"`
	}
	secrets := make([]secretView, 0, len(s.Config.Secrets))
	for _, sec := range s.Config.Secrets {
		secrets = append(secrets, secretView{Name: sec.Name, Provider: sec.Provider})
	}

	providers := make([]string, 0, len(s.Config.Providers))
	for name := range s.Config.Providers {
		providers = append(providers, name)
	}

	resp := map[string]interface{}{
		"secrets":   secrets,
		"providers": providers,
	}
	if err := json.NewEncoder(w).Encode(resp); err != nil {
		s.Logger.Error("Failed to encode config/raw response", zap.Error(err))
	}
}

func (s *RESTServer) handleHealth(w http.ResponseWriter, r *http.Request) {
	_, _ = fmt.Fprintf(w, `{"status":"up"}`)
}

func (s *RESTServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	severity := r.URL.Query().Get("severity")

	w.Header().Set("Content-Type", "application/json")
	events := s.EventStore.GetLast(limit, severity)

	if len(events) == 0 {
		_, _ = w.Write([]byte("[]"))
		return
	}
	if err := json.NewEncoder(w).Encode(events); err != nil {
		s.Logger.Error("Failed to encode events response", zap.Error(err))
	}
}

// wsRecheck returns the periodic "is this connection's credential still
// valid" predicate, or nil when there is nothing to re-verify (open mode).
// A bearer connection is re-verified against the configured token (so a
// rotated DSO_AUTH_TOKEN ends it); a session connection is re-checked with
// Peek, which sees logout, revoke-others, idle expiry and absolute expiry
// without refreshing the idle timer.
func (s *RESTServer) wsRecheck(r *http.Request, method authMethod, sess *webuiauth.Session) func() bool {
	switch method {
	case authBearer:
		token := strings.TrimPrefix(strings.TrimSpace(r.Header.Get("Authorization")), "Bearer ")
		return func() bool { return s.Auth.Enabled() && s.Auth.Verify(token) == nil }
	case authSession:
		if sess == nil || s.WebUIAuth == nil {
			return func() bool { return false }
		}
		token := sess.Token
		return func() bool { return s.WebUIAuth.Peek(token) == nil }
	}
	return nil
}

func (s *RESTServer) handleEventWS(w http.ResponseWriter, r *http.Request) {
	if s.Hub.ClientCount() >= maxHubClients {
		http.Error(w, "too many active connections", http.StatusServiceUnavailable)
		return
	}

	// Defense in depth: the gate in ServeHTTP has already authenticated this
	// request; re-derive the method here so the connection can be re-verified
	// for its whole lifetime (see Client.recheck). Credentials are only ever
	// read from the Authorization header or the session cookie, never the URL.
	method, sess := s.authenticate(r)
	if method == authNone {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}

	conn, err := s.wsUpgrader().Upgrade(w, r, nil)
	if err != nil {
		s.Logger.Error("WebSocket upgrade failed", zap.Error(err))
		return
	}

	client := &Client{
		hub:     s.Hub,
		conn:    conn,
		send:    make(chan Event, 256),
		recheck: s.wsRecheck(r, method, sess),
	}

	// Push last N events synchronously on connect
	limitStr := r.URL.Query().Get("limit")
	limit := 50
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	severity := r.URL.Query().Get("severity")

	// Register the client with the hub before starting pumps so writePump is the
	// sole goroutine that calls conn.WriteJSON — websocket.Conn is not goroutine-safe.
	s.Hub.register <- client
	go client.writePump()
	go client.readPump(r.Context())

	// Push historical events through the send channel (never directly on conn).
	initialEvents := s.EventStore.GetLast(limit, severity)
	for _, ev := range initialEvents {
		select {
		case client.send <- ev:
		default:
			// Client buffer full; skip remaining history rather than block.
		}
	}
}

func (s *RESTServer) handleSecretUpdate(w http.ResponseWriter, r *http.Request) {
	// Authentication (HMAC signature, or the deprecated bearer token) and the
	// bounded body read happen here; see webhook_auth.go.
	body, ok := s.authenticateWebhook(w, r)
	if !ok {
		return
	}

	var payload WebhookPayload
	if ierr := json.Unmarshal(body, &payload); ierr != nil {
		http.Error(w, "Invalid Payload", http.StatusBadRequest)
		return
	}

	s.Logger.Info("Webhook received", zap.String("secret", payload.SecretName), zap.String("provider", payload.Provider))

	var targetSecret *config.SecretMapping
	for _, sec := range s.Config.Secrets {
		if sec.Name == payload.SecretName {
			targetSecret = &sec
			break
		}
	}

	if targetSecret == nil {
		http.Error(w, "Secret not configured", http.StatusNotFound)
		return
	}

	pName := payload.Provider
	if pName == "" {
		pName = targetSecret.Provider
	}
	if pName == "" {
		// Default to first provider
		for k := range s.Config.Providers {
			pName = k
			break
		}
	}
	pCfg, ok := s.Config.Providers[pName]
	if !ok {
		http.Error(w, "Provider not found", http.StatusBadRequest)
		return
	}

	if err := audit.Admit(audit.AdmitRotation); err != nil {
		s.Logger.Warn("Webhook rotation refused by the audit mode", zap.String("secret", targetSecret.Name))
		writeModeRefused(w)
		return
	}

	eng, ok := s.rotationEngine()
	if !ok {
		s.Logger.Error("Webhook rotation refused: the managed rotation engine is unavailable", zap.String("secret", targetSecret.Name))
		writeRotationUnavailable(w)
		return
	}
	err := eng.HandleWebhook(pName, pCfg, *targetSecret, payload.Timestamp)
	if err != nil {
		s.Logger.Error("Webhook execution failed", zap.Error(err), zap.String("secret", targetSecret.Name))
		http.Error(w, "Internal rotation failure", http.StatusInternalServerError)
		return
	}

	w.WriteHeader(http.StatusAccepted)
	_, _ = fmt.Fprintf(w, `{"status":"accepted"}`)
}

// handleLogs returns recent runtime events from the in-memory EventStore.
// OPS-C3: previously this returned a hardcoded {"status":"up"} stub that
// fabricated nothing useful. It now serves the same real event data as
// /api/events so operators get actual runtime logs instead of a placeholder.
func (s *RESTServer) handleLogs(w http.ResponseWriter, r *http.Request) {
	limitStr := r.URL.Query().Get("limit")
	limit := 100
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	severity := r.URL.Query().Get("severity")

	w.Header().Set("Content-Type", "application/json")

	if s.EventStore == nil {
		_, _ = w.Write([]byte("[]"))
		return
	}

	events := s.EventStore.GetLast(limit, severity)
	if len(events) == 0 {
		_, _ = w.Write([]byte("[]"))
		return
	}
	if err := json.NewEncoder(w).Encode(events); err != nil {
		s.Logger.Error("Failed to encode logs response", zap.Error(err))
	}
}

// ContainerSummary is the wire shape for one entry in GET /api/containers.
// Deliberately omits ComposePath's sibling secret *values* -- Secrets here
// is the list of secret *names* a container depends on (already exposed via
// /api/secrets' active_secrets), never the secret material itself. ComposePath
// is included: it is a local filesystem path to a compose file the operator
// themselves configured, not a credential, and is useful for identifying
// which stack a container belongs to.
type ContainerSummary struct {
	ID          string   `json:"id"`
	Strategy    string   `json:"strategy"`
	ComposePath string   `json:"compose_path,omitempty"`
	Secrets     []string `json:"secrets"`
	// Degraded/DegradedReason are additive (Phase 3): populated from
	// ReloaderController.IsDegraded(tc.ID). Note this only matches the
	// common case where the degraded map's key is the container ID; a
	// container registered under its Docker Compose service name (see
	// watcher.ReloaderController.IsDegraded's doc comment) won't match
	// here -- a known, documented limitation of this MVP, not a silent gap.
	Degraded       bool   `json:"degraded"`
	DegradedReason string `json:"degraded_reason,omitempty"`
	// Name/Image/Status/Health/Ports are additive (Phase 4), sourced from
	// watcher.ListDockerContainerInfo -- an explicit, hand-built DTO that
	// never serializes a raw Docker inspect object. Empty/omitted when the
	// container no longer exists in Docker (e.g. a stale target) so the
	// frontend can render "Not available" honestly rather than a fabricated
	// value.
	Name   string   `json:"name,omitempty"`
	Image  string   `json:"image,omitempty"`
	Status string   `json:"status,omitempty"`
	Health string   `json:"health,omitempty"`
	Ports  []string `json:"ports,omitempty"`
}

// handleContainers returns the containers DSO currently tracks for
// rotation/reload, read live from the ReloaderController's Targets map,
// enriched with safe Docker metadata (name/image/status/health/ports) from
// a single ListDockerContainerInfo call. Read-only: this endpoint never
// mutates Targets or triggers any action against a container -- exposing a
// "rotate now" style write is explicitly out of scope here.
func (s *RESTServer) handleContainers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	res := []ContainerSummary{}
	if s.Reloader != nil {
		var dockerInfo map[string]watcher.DockerContainerInfo
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		info, err := s.Reloader.ListDockerContainerInfo(ctx)
		if err != nil {
			// Docker metadata is enrichment, not the source of truth for
			// which containers DSO tracks -- a Docker-side failure here
			// degrades individual rows to "Not available" fields rather
			// than failing the whole endpoint.
			s.Logger.Warn("Failed to list Docker container metadata", zap.Error(err))
		} else {
			dockerInfo = info
		}

		s.Reloader.Targets.Range(func(key, value interface{}) bool {
			tc, ok := value.(*watcher.TargetContainer)
			if !ok || tc == nil {
				return true
			}
			secrets := tc.Secrets
			if secrets == nil {
				secrets = []string{}
			}
			reason, degraded := s.Reloader.IsDegraded(tc.ID)
			summary := ContainerSummary{
				ID:             tc.ID,
				Strategy:       tc.Strategy,
				ComposePath:    tc.ComposePath,
				Secrets:        secrets,
				Degraded:       degraded,
				DegradedReason: reason,
			}
			if di, found := dockerInfo[tc.ID]; found {
				summary.Name = di.Name
				summary.Image = di.Image
				summary.Status = di.Status
				summary.Health = di.Health
				summary.Ports = di.Ports
			}
			res = append(res, summary)
			return true
		})
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"containers":  res,
		"total_count": len(res),
	}); err != nil {
		s.Logger.Error("Failed to encode containers response", zap.Error(err))
	}
}

// handleDrift computes, live and read-only, whether DSO's declared
// secret/container mappings (Config.Secrets[].Targets.Containers) match
// Docker's currently running containers (watcher.ReloaderController.
// ComputeDrift). Nothing is persisted -- every call recomputes from the
// already-loaded config and a single fresh Docker container list, so the
// response is always current and there is no drift-history storage of any
// kind. A nil Reloader (e.g. in older test constructions) yields the
// honest empty/healthy response rather than panicking, matching
// handleContainers' existing convention just above.
func (s *RESTServer) handleDrift(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	summary := watcher.DriftSummary{}
	findings := []watcher.DriftFinding{}

	if s.Reloader != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		sum, f, err := s.Reloader.ComputeDrift(ctx)
		if err != nil {
			s.Logger.Error("Failed to compute drift", zap.Error(err))
			http.Error(w, "Failed to compute drift", http.StatusInternalServerError)
			return
		}
		summary = *sum
		findings = f
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"summary":  summary,
		"findings": findings,
	}); err != nil {
		s.Logger.Error("Failed to encode drift response", zap.Error(err))
	}
}

// analyticsCurrentState mirrors the exact live data GET /api/secrets,
// /api/containers, and /api/drift already expose -- this handler calls the
// same underlying primitives directly (Cache.ListKeys, Reloader.Targets,
// Reloader.ComputeDrift, Reloader.DegradedServices) rather than performing
// an internal HTTP round-trip or re-implementing the Docker/cache queries
// those handlers already do. Every field is a pointer so nil (JSON null)
// can distinguish "genuinely zero" from "this source is unavailable" --
// never fabricate a 0 for data that couldn't actually be read.
type analyticsCurrentState struct {
	ManagedSecrets     *int `json:"managed_secrets"`
	ContainersTargeted *int `json:"containers_targeted"`
	Drifted            *int `json:"drifted"`
	Degraded           *int `json:"degraded"`
}

// analyticsCounters are the Phase 3 process-lifetime-only counters from
// pkg/observability/counters.go. Explicitly labeled "since_restart" in
// both the JSON note and the field grouping -- these are never an
// all-time total and must never be presented as one.
type analyticsCounters struct {
	RotationSuccessTotal  uint64 `json:"rotation_success_total"`
	RotationFailureTotal  uint64 `json:"rotation_failure_total"`
	InjectionSuccessTotal uint64 `json:"injection_success_total"`
	InjectionFailureTotal uint64 `json:"injection_failure_total"`
	Note                  string `json:"note"`
}

// analyticsRecentActivity slices the same bounded, in-memory EventStore
// every other page already reads (/api/events, /api/audit, /api/logs) --
// no separate history store, no duplicated data source.
type analyticsRecentActivity struct {
	SuccessfulRotations []Event `json:"successful_rotations"`
	FailedRotations     []Event `json:"failed_rotations"`
	InjectionFailures   []Event `json:"injection_failures"`
	RecentFailures      []Event `json:"recent_failures"`
}

const analyticsRecentActivityLimit = 10

// handleAnalytics computes DSO's Operational Analytics Overview (Phase 3).
// Every value is either read live from an existing source (current state)
// or from the small in-memory counters in pkg/observability (since
// restart) -- there is no new persistence, no new Docker/provider queries,
// and no metric that could ever carry a secret value. A missing dependency
// (nil Cache/Reloader/EventStore) leaves the corresponding field null
// rather than a fabricated zero, and never fails the whole request unless
// ComputeDrift itself errors (a live Docker call, same failure mode
// handleDrift already has).
func (s *RESTServer) handleAnalytics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	current := analyticsCurrentState{}
	degradedServices := []watcher.DegradedService{}

	if s.Cache != nil {
		n := len(s.Cache.ListKeys())
		current.ManagedSecrets = &n
	}

	if s.Reloader != nil {
		n := 0
		s.Reloader.Targets.Range(func(_, _ interface{}) bool { n++; return true })
		current.ContainersTargeted = &n

		degradedServices = s.Reloader.DegradedServices()
		degradedCount := len(degradedServices)
		current.Degraded = &degradedCount

		ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		summary, _, err := s.Reloader.ComputeDrift(ctx)
		if err != nil {
			s.Logger.Error("Failed to compute drift for analytics", zap.Error(err))
			http.Error(w, "Failed to compute analytics", http.StatusInternalServerError)
			return
		}
		drifted := summary.Drifted
		current.Drifted = &drifted
	}

	counters := analyticsCounters{
		RotationSuccessTotal:  observability.RotationSuccessTotal.Load(),
		RotationFailureTotal:  observability.RotationFailureTotal.Load(),
		InjectionSuccessTotal: observability.InjectionSuccessTotal.Load(),
		InjectionFailureTotal: observability.InjectionFailureTotal.Load(),
		Note:                  "Since last agent restart -- not an all-time total.",
	}

	activity := analyticsRecentActivity{
		SuccessfulRotations: []Event{},
		FailedRotations:     []Event{},
		InjectionFailures:   []Event{},
		RecentFailures:      []Event{},
	}
	if s.EventStore != nil {
		for _, ev := range s.EventStore.GetLast(0, "") {
			eventType, _ := ev["event_type"].(string)
			status, _ := ev["status"].(string)

			switch {
			case eventType == string(notify.RotationSucceeded) && len(activity.SuccessfulRotations) < analyticsRecentActivityLimit:
				activity.SuccessfulRotations = append(activity.SuccessfulRotations, ev)
			case eventType == string(notify.RotationFailed) && len(activity.FailedRotations) < analyticsRecentActivityLimit:
				activity.FailedRotations = append(activity.FailedRotations, ev)
			}
			if eventType == "signal_failed" && len(activity.InjectionFailures) < analyticsRecentActivityLimit {
				activity.InjectionFailures = append(activity.InjectionFailures, ev)
			}
			if status == "failure" && len(activity.RecentFailures) < analyticsRecentActivityLimit {
				activity.RecentFailures = append(activity.RecentFailures, ev)
			}
		}
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"current":           current,
		"since_restart":     counters,
		"recent_activity":   activity,
		"degraded_services": degradedServices,
	}); err != nil {
		s.Logger.Error("Failed to encode analytics response", zap.Error(err))
	}
}

// handleAlerts serves GET /api/alerts: a read-only snapshot of
// internal/alert.Evaluator's current state (both firing and resolved
// alerts, newest-triggered first). A nil s.Alerts (older test
// constructions, or a REST server started without the evaluator wired)
// returns a clean empty list rather than a 500 -- there being no alert
// subsystem configured is not an error condition for this endpoint.
func (s *RESTServer) handleAlerts(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	alerts := []alert.Alert{}
	if s.Alerts != nil {
		alerts = s.Alerts.Alerts()
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"alerts":      alerts,
		"total_count": len(alerts),
	}); err != nil {
		s.Logger.Error("Failed to encode alerts response", zap.Error(err))
	}
}

// handleAudit serves the "Audit History" view of the same in-memory
// EventStore that backs /api/events and /api/logs -- DSO has no separate
// persistent audit-events table, so this deliberately reuses the real
// runtime event log rather than fabricating a richer audit shape. The
// distinction from /api/logs is presentational (the WebUI labels this view
// "Audit History" and highlights actor/resource/result columns), not a
// different data source. Like /api/logs, this is a bounded, in-memory,
// non-persistent-across-restart log -- it is NOT a durable audit trail.
func (s *RESTServer) handleAudit(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == "/api/audit/export" {
		s.handleAuditExport(w, r)
		return
	}
	if r.URL.Path == "/api/audit/status" {
		s.handleAuditStatus(w, r)
		return
	}
	if r.URL.Path == "/api/audit/verify" {
		s.handleAuditVerify(w, r)
		return
	}
	if r.URL.Path == "/api/audit/auth-activity" {
		s.handleAuthActivity(w, r)
		return
	}
	limitStr := r.URL.Query().Get("limit")
	limit := 200
	if limitStr != "" {
		if l, err := strconv.Atoi(limitStr); err == nil && l > 0 {
			limit = l
		}
	}
	severity := r.URL.Query().Get("severity")

	w.Header().Set("Content-Type", "application/json")

	if s.EventStore == nil {
		_, _ = w.Write([]byte("[]"))
		return
	}

	events := s.EventStore.GetLast(limit, severity)
	if len(events) == 0 {
		_, _ = w.Write([]byte("[]"))
		return
	}
	if err := json.NewEncoder(w).Encode(events); err != nil {
		s.Logger.Error("Failed to encode audit response", zap.Error(err))
	}
}

// handleAuditStatus reports, cheaply and without verifying the chain, whether
// the durable audit file is active and how many events failed to persist since
// start. "durable_enabled" means a sink is installed, not that the chain is
// valid: only /api/audit/export (and `dso audit verify`) verify it.
func (s *RESTServer) handleAuditStatus(w http.ResponseWriter, _ *http.Request) {
	st := durableStatusFn()
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"durable_enabled": st.Enabled,
		"write_failures":  st.WriteFailures,
		"owned":           st.Owned,
		"healthy":         st.Healthy,
		"broken":          st.BrokenReason != "",
		"broken_reason":   st.BrokenReason,
	}); err != nil {
		s.Logger.Error("Failed to encode audit status", zap.Error(err))
	}
}

// handleAuditVerify inspects the durable audit file and verifies its hash chain
// using audit.ReadVerified(path). It is read-only and never modifies the file.
func (s *RESTServer) handleAuditVerify(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")

	path := audit.DurablePath()
	if path == "" {
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "unavailable",
			"reason": "Durable audit is not enabled",
		})
		return
	}

	count, tipSeq := 0, uint64(0)
	err := audit.StreamVerified(path, func(r audit.Record) error { count, tipSeq = count+1, r.Seq; return nil })
	if err != nil {
		if errors.Is(err, audit.ErrChain) {
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"status": "integrity_failure",
				"reason": err.Error(),
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"status": "unavailable",
			"reason": err.Error(),
		})
		return
	}

	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"status":       "verified",
		"record_count": count,
		"tip_seq":      tipSeq,
	})
}

// handleAuditExport streams the durable, hash-chained audit file as NDJSON after
// verifying the whole chain. It is read-only. When no durable sink is active it
// answers 503, and when the chain fails verification it answers 500 without
// streaming anything (a tampered export must not look valid). The chain is
// tamper-evident only, see audit.DurableSink for its limits.
func (s *RESTServer) handleAuditExport(w http.ResponseWriter, r *http.Request) {
	path := audit.DurablePath()
	if path == "" {
		http.Error(w, "Durable audit is not enabled", http.StatusServiceUnavailable)
		return
	}
	// Verified while staged in a private temporary file: nothing is sent unless the whole chain verified.
	spool, err := audit.SpoolVerified(path, "", 0, func(w io.Writer, rec audit.Record) error {
		return json.NewEncoder(w).Encode(rec) // #nosec G117 -- Record carries the secret name only
	})
	if err != nil {
		s.Logger.Error("Durable audit export refused: chain verification failed", zap.Error(err))
		http.Error(w, "Audit chain verification failed", http.StatusInternalServerError)
		return
	}
	defer func() { _ = spool.Close(); _ = os.Remove(spool.Name()) }()
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Content-Disposition", `attachment; filename="dso-audit.ndjson"`)
	w.Header().Set("Cache-Control", "no-store")
	_, _ = io.Copy(w, spool)
}

// sessionView is the wire shape for one entry in GET /api/sessions.
// Session.Token is deliberately never included -- it is a live bearer
// credential for that session, and DSO's single-operator model means any
// other authenticated caller could otherwise hijack a listed session simply
// by reading this response.
type sessionView struct {
	ID         string `json:"id"`
	Username   string `json:"username"`
	CreatedAt  string `json:"created_at"`
	LastSeenAt string `json:"last_seen_at"`
	Current    bool   `json:"current"`
	// IdleExpiresAt and AbsoluteExpiresAt are server-computed deadlines (RFC 3339);
	// AbsoluteExpiresAt is omitted when no absolute lifetime is configured.
	IdleExpiresAt     string `json:"idle_expires_at"`
	AbsoluteExpiresAt string `json:"absolute_expires_at,omitempty"`
	Status            string `json:"status"` // active | expired
	// UserAgent is the browser-reported User-Agent at login (client-supplied text, not a
	// verified device identity). ClientIP is the login address under the trusted-proxy
	// rules; either is omitted when unknown.
	UserAgent string `json:"user_agent,omitempty"`
	ClientIP  string `json:"client_ip,omitempty"`
}

// handleSessionsList returns the active sessions for the single configured
// operator identity (see internal/webuiauth). DSO has no multi-user store,
// so this is not a user list -- every session belongs to the same operator,
// typically one per logged-in browser/device.
func (s *RESTServer) handleSessionsList(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	if r.Method != http.MethodGet {
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}

	currentID := ""
	if t := webuiauth.TokenFromRequest(r); t != "" {
		currentID = webuiauth.SessionID(t)
	}
	snaps := s.WebUIAuth.Snapshots()
	out := make([]sessionView, 0, len(snaps))
	for _, sn := range snaps {
		v := sessionView{
			ID:            sn.ID,
			Username:      sn.Username,
			CreatedAt:     sn.CreatedAt.UTC().Format(time.RFC3339),
			LastSeenAt:    sn.LastSeenAt.UTC().Format(time.RFC3339),
			Current:       currentID != "" && sn.ID == currentID,
			IdleExpiresAt: sn.IdleExpiresAt.UTC().Format(time.RFC3339),
			Status:        "active",
			UserAgent:     sn.UserAgent,
			ClientIP:      sn.ClientIP,
		}
		if !sn.AbsoluteExpiresAt.IsZero() {
			v.AbsoluteExpiresAt = sn.AbsoluteExpiresAt.UTC().Format(time.RFC3339)
		}
		if sn.Expired {
			v.Status = "expired"
		}
		out = append(out, v)
	}

	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(out); err != nil {
		s.Logger.Error("Failed to encode sessions response", zap.Error(err))
	}
}

// handleSessionRevoke signs out one other session by its opaque id (as listed
// by GET /api/sessions). The caller's own session is refused (409): it ends via
// logout. An unknown id is 404 and is not audited as a revocation.
func (s *RESTServer) handleSessionRevoke(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.ID == "" {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "Request body too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "Invalid Payload", http.StatusBadRequest)
		return
	}
	revoked, isCurrent := s.WebUIAuth.RevokeByID(body.ID, webuiauth.TokenFromRequest(r))
	switch {
	case isCurrent:
		http.Error(w, "Cannot revoke the current session; use logout", http.StatusConflict)
		return
	case !revoked:
		http.Error(w, "Session not found", http.StatusNotFound)
		return
	}
	observability.RESTSessionsRevokedTotal.Inc()
	audit.Log(r.Context(), auditSessionRevokeEvent, s.actorFromContext(r).Name, "", "", "", "success")
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

// handleSessionsRevokeOthers signs out every session for the operator
// identity except the caller's own current session.
func (s *RESTServer) handleSessionsRevokeOthers(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}

	currentToken := webuiauth.TokenFromRequest(r)
	removed := s.WebUIAuth.LogoutOthers(currentToken)
	observability.RESTSessionsRevokedTotal.Add(float64(removed))
	audit.Log(r.Context(), auditSessionsRevokeEvent, s.actorFromContext(r).Name, "", "", "", "success")

	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"revoked": removed,
	}); err != nil {
		s.Logger.Error("Failed to encode revoke-others response", zap.Error(err))
	}
}

// handleEmergencyAccessRemoval (H2-D.5) revokes every session for the operator identity, the caller's own
// current session included -- unlike handleSessionsRevokeOthers, there is no survivor. It is a protective
// action: the revocation runs first, unconditionally, and the audit record is a best-effort report of what
// already happened, never a precondition for it (ClassProtective; see internal/audit/classify.go).
func (s *RESTServer) handleEmergencyAccessRemoval(w http.ResponseWriter, r *http.Request) {
	if s.WebUIAuth == nil {
		http.Error(w, "WebUI is disabled", http.StatusNotFound)
		return
	}
	actor := s.actorFromContext(r).Name
	removed := s.WebUIAuth.LogoutOthers("") // no token in the session map can equal "": every session is removed
	observability.RESTSessionsRevokedTotal.Add(float64(removed))
	audit.Log(r.Context(), auditEmergencyAccessRemovalEvent, actor, "", "", "", "success")
	http.SetCookie(w, s.WebUIAuth.ExpiredCookie()) // the caller's own session is gone too
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"status":  "ok",
		"revoked": removed,
	}); err != nil {
		s.Logger.Error("Failed to encode emergency-revoke response", zap.Error(err))
	}
}

// integrationView is the wire shape for one entry in GET /api/integrations.
// Never includes credentials -- webhook auth tokens and provider secrets are
// deliberately omitted, only "configured" booleans are exposed.
type integrationView struct {
	Name           string `json:"name"`
	Type           string `json:"type"`
	Enabled        bool   `json:"enabled"`
	AuthConfigured bool   `json:"auth_configured,omitempty"`
	ProviderCount  int    `json:"provider_count,omitempty"`
}

// handleIntegrations returns a read-only summary of the integrations DSO
// actually has configured: the inbound secret-update webhook
// (Config.Agent.Watch.Webhook) and the configured secret providers
// (Config.Providers). DSO's current branch has no general plugin/integration
// registry (that lives only on advanced-platform behind internal/plugins +
// SQLite, out of scope for this phase) -- this endpoint surfaces what the
// loaded config already authoritatively knows, nothing more, and supports no
// mutation.
func (s *RESTServer) handleIntegrations(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	out := []integrationView{}
	if s.Config != nil {
		webhook := s.Config.Agent.Watch.Webhook
		out = append(out, integrationView{
			Name:           "secret-update-webhook",
			Type:           "webhook",
			Enabled:        webhook.Enabled,
			AuthConfigured: webhook.AuthToken != "" || webhook.HMACSecret != "",
		})

		providerCount := len(s.Config.Providers)
		out = append(out, integrationView{
			Name:          "secret-providers",
			Type:          "provider",
			Enabled:       providerCount > 0,
			ProviderCount: providerCount,
		})
	}

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"integrations": out,
		"total_count":  len(out),
	}); err != nil {
		s.Logger.Error("Failed to encode integrations response", zap.Error(err))
	}
}

// secretNamePattern bounds what a valid secret name may look like -- the
// same conservative charset DSO's config already expects for Compose
// secret/env names. Used only to reject obviously-malformed input before it
// ever reaches the rotation engine; the authoritative existence check is still
// "is this name one of s.Config.Secrets" below.
var secretNamePattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,255}$`)

// manualRotationTimeout bounds one manual rotation (all matched containers).
// It is a backstop for a hung Docker daemon, deliberately well above the
// per-container health timeout (60s default) and the stale-lock reclaim (5m)
// so the rotation's own timeouts and rollback fire first. A variable so tests
// can shorten it.
var manualRotationTimeout = 15 * time.Minute

// startManualRotation starts the rotation of secretName under a context that
// outlives the HTTP request: derived from the daemon context, bounded by
// manualRotationTimeout and cancelled when the asynchronous work completes (or
// immediately if nothing was started).
//
// The rotation is started through the trigger engine's managed entry point
// (RotationEngine.RotateSecretManually): the same journal record, operation guard,
// completion handling and applied-version ledger reconciliation as an automatic
// rotation. This handler holds no journal or ledger logic of its own and has no
// fallback: without an engine it returns errRotationEngineUnavailable and starts
// nothing.
func (s *RESTServer) startManualRotation(secretName, actor string) error {
	eng, ok := s.rotationEngine()
	if !ok {
		return errRotationEngineUnavailable
	}
	base := s.rotationBaseCtx
	if base == nil {
		base = context.Background()
	}
	rotCtx, cancel := context.WithTimeout(base, manualRotationTimeout)
	done := func(rotErr error) {
		cancel()
		if rotErr != nil {
			s.Logger.Warn("Manual rotation finished with an error",
				zap.String("secret", secretName), zap.Error(rotErr))
			return
		}
		s.Logger.Info("Manual rotation finished", zap.String("secret", secretName))
	}
	err := eng.RotateSecretManually(rotCtx, secretName, actor, done)
	if err != nil {
		cancel() // nothing was started; onComplete will not run
	}
	return err
}

// errRotationEngineUnavailable: no managed rotation engine is configured.
var errRotationEngineUnavailable = errors.New("managed rotation engine unavailable")

// handleSecretRotate implements POST /api/secrets/{name}/rotate -- the WebUI's
// one manual-rotation entry point. It starts the rotation through the managed
// trigger engine (RotationEngine.RotateSecretManually), the same lifecycle as
// every automatic rotation. No second rotation engine exists here and there is no
// engine-less fallback: without an engine the endpoint answers 503
// (rotation_engine_unavailable) after the authentication/CSRF/Origin gates and
// input validation, and starts nothing. This handler only decides whether to
// call the engine and how to report the synchronous outcome.
//
// SECURITY: this handler never reads, logs, or returns a secret value -- it
// only ever handles the secret's *name*, which is metadata, not the secret
// itself. The response body is a bare synchronous accept/reject signal; the
// actual rotation *outcome* (success/failure) is reported asynchronously via
// the existing EventStore/WebSocket rotation_succeeded/rotation_failed
// events (see internal/agent/trigger.go's emitEvent), exactly like every
// other rotation trigger (sync, watcher, webhook). The WebUI is expected to
// watch those events rather than treat HTTP 200 here as "rotation done".
func (s *RESTServer) handleSecretRotate(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	// Path is "/api/secrets/{name}/rotate".
	trimmed := strings.TrimPrefix(r.URL.Path, "/api/secrets/")
	name := strings.TrimSuffix(trimmed, "/rotate")
	name = strings.TrimSpace(name)

	if name == "" || !secretNamePattern.MatchString(name) {
		http.Error(w, "Invalid or missing secret name", http.StatusBadRequest)
		return
	}

	// Confirm the name refers to an actually-configured secret before
	// invoking any rotation machinery -- this is the authoritative existence
	// check (the regex above only rejects garbage input shapes).
	known := false
	if s.Config != nil {
		for _, sec := range s.Config.Secrets {
			if sec.Name == name {
				known = true
				break
			}
		}
	}
	if !known {
		http.Error(w, "Unknown secret", http.StatusNotFound)
		return
	}

	actor := s.actorFromContext(r).String()

	if err := audit.Admit(audit.AdmitRotation); err != nil {
		audit.Log(r.Context(), "manual_rotation_triggered", actor, "", name, "", "failure")
		writeModeRefused(w)
		return
	}

	// TriggerReload returns quickly: synchronously it either finds no
	// managed containers for this secret (error, no rotation happened) or
	// kicks off the real rotation work asynchronously and returns nil right
	// away -- so this handler never blocks the HTTP request on the actual
	// rotation, which can take much longer than a request timeout should
	// allow.
	//
	// The rotation goroutines keep using the context they were started with,
	// and net/http cancels r.Context() as soon as this handler returns, so the
	// request context must NOT be handed to TriggerReload. The rotation runs
	// under the daemon context instead (cancelled on agent shutdown) bounded by
	// manualRotationTimeout, and is released when the rotation finishes.
	ctx := r.Context()
	err := s.startManualRotation(name, actor)

	status := "success"
	if err != nil {
		status = "failure"
	}
	observability.RESTManualRotationRequestsTotal.WithLabelValues(status).Inc()
	audit.Log(ctx, "manual_rotation_triggered", actor, "", name, "", status)

	if err != nil {
		s.Logger.Warn("Manual rotation request rejected", zap.String("secret", name), zap.Error(err))
		switch {
		case errors.Is(err, errRotationEngineUnavailable):
			s.Logger.Error("Manual rotation refused: the managed rotation engine is unavailable", zap.String("secret", name))
			writeRotationUnavailable(w)
		case errors.Is(err, agent.ErrManualBusy):
			http.Error(w, "Another rotation of this secret is in progress; retry shortly", http.StatusConflict)
		case errors.Is(err, agent.ErrManualNoTargets), errors.Is(err, agent.ErrManualUnknownSecret):
			http.Error(w, "No managed containers use this secret", http.StatusNotFound)
		default:
			http.Error(w, "The rotation could not be started", http.StatusServiceUnavailable)
		}
		return
	}

	w.WriteHeader(http.StatusAccepted)
	if encErr := json.NewEncoder(w).Encode(map[string]interface{}{
		"status": "accepted",
		"secret": name,
	}); encErr != nil {
		s.Logger.Error("Failed to encode rotate response", zap.Error(encErr))
	}
}

// handleNotificationsTest implements POST /api/integrations/notifications/test.
// It reuses cli.RunNotificationsTest -- the exact same synthetic-event
// delivery logic behind `dso notifications test` -- rather than
// duplicating any webhook-delivery code in the REST layer. No payload is
// accepted from the browser (the request body, if any, is ignored) and no
// real secret material is ever sent; the synthetic event carries only the
// literal strings "test-provider"/"test-secret" (see notify.NewEvent usage
// in cli.RunNotificationsTest).
func (s *RESTServer) handleNotificationsTest(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	actor := s.actorFromContext(r).String()

	results, err := notify.RunTest(r.Context(), s.Config)

	failed := 0
	for _, res := range results {
		if !res.Success {
			failed++
		}
	}
	status := "success"
	if err != nil || failed > 0 {
		status = "failure"
	}
	audit.Log(r.Context(), "test_notification_sent", actor, "", "", "", status)

	if err != nil {
		s.Logger.Warn("Notification test failed", zap.Error(err))
		http.Error(w, "Notification test could not be run", http.StatusInternalServerError)
		return
	}

	if encErr := json.NewEncoder(w).Encode(map[string]interface{}{
		"status":      status,
		"results":     results,
		"total_count": len(results),
		"failed":      failed,
	}); encErr != nil {
		s.Logger.Error("Failed to encode notifications/test response", zap.Error(encErr))
	}
}

func (s *RESTServer) handleListSecrets(w http.ResponseWriter, r *http.Request) {
	// For production, we would want more detail here.
	// For now, listing keys in the cache.
	w.Header().Set("Content-Type", "application/json")

	if s.Cache == nil {
		http.Error(w, "Cache not initialized", http.StatusInternalServerError)
		return
	}

	keys := s.Cache.ListKeys()

	type SecretResponse struct {
		Name            string `json:"name"`
		Provider        string `json:"provider"`
		Status          string `json:"status"`
		LastSyncedAt    string `json:"last_synced_at"`
		LastUpdatedAt   string `json:"last_updated_at"`
		LastError       string `json:"last_error,omitempty"`
		InjectionType   string `json:"injection_type"`
		MountPath       string `json:"mount_path,omitempty"`
		Version         string `json:"version,omitempty"`
		RotationEnabled bool   `json:"rotation_enabled"`
		AutoSyncEnabled bool   `json:"auto_sync_enabled"`
	}

	// Build a lookup map from config for rotation and injection metadata.
	type secretMeta struct {
		rotationEnabled bool
		injectionType   string
	}
	configMeta := make(map[string]secretMeta)
	if s.Config != nil {
		for _, sec := range s.Config.Secrets {
			injType := "env"
			if sec.Inject.Type != "" {
				injType = sec.Inject.Type
			}
			configMeta[sec.Name] = secretMeta{
				rotationEnabled: sec.Rotation.Enabled,
				injectionType:   injType,
			}
		}
	}

	res := []SecretResponse{}
	for _, k := range keys {
		parts := strings.SplitN(k, ":", 2)
		prov := "unknown"
		name := k
		if len(parts) == 2 {
			prov = parts[0]
			name = parts[1]
		}

		meta := configMeta[name]
		res = append(res, SecretResponse{
			Name:            name,
			Provider:        prov,
			Status:          "synced", // key is present in cache → it was successfully synced
			InjectionType:   meta.injectionType,
			RotationEnabled: meta.rotationEnabled,
			// LastSyncedAt, LastUpdatedAt, Version omitted — not yet tracked; omitempty prevents fabrication
		})
	}

	// OPS-C3: never fabricate secret state. When the live cache is empty (the
	// normal state on first startup or in Local Mode) return an empty list rather
	// than injecting fictional secrets. Reviewers and operators must see real data.

	if err := json.NewEncoder(w).Encode(map[string]interface{}{
		"active_secrets": res,
		"total_count":    len(res),
	}); err != nil {
		s.Logger.Error("Failed to encode secrets list response", zap.Error(err))
	}
}

// StartRESTServer starts the REST API server on the specified address with secure
// timeouts and returns a shutdown function.
//
// SEC-C1: if the server is asked to bind to a non-loopback address while
// DSO_AUTH_TOKEN is unset, startup fails with an error instead of silently
// serving an unauthenticated secrets API to the network. F-E1: a loopback
// bind without a token (and without the WebUI) still starts, but protected
// routes return 401 unless DSO_ALLOW_UNAUTHENTICATED_LOOPBACK=1 is set (see
// enforceCredentialPolicy).
// The shutdown function should be called on graceful agent shutdown to properly
// close connections.
const (
	minAuthTokenBytes = 16  // brute-force floor
	maxAuthTokenBytes = 512 // prevents constant-time compare from touching megabytes
)

func StartRESTServer(ctx context.Context, addr string, cache *agent.SecretCache, triggerEngine *agent.TriggerEngine, cfg *config.Config, logger *zap.Logger, reloader *watcher.ReloaderController) (func(), error) {
	shutdown, _, err := StartRESTServerSupervised(ctx, addr, cache, triggerEngine, cfg, logger, reloader)
	return shutdown, err
}

// listenFunc creates the API listener. A variable so tests can inject bind
// failures and listeners that die after startup.
var listenFunc = net.Listen

// restShutdownTimeout is the grace period shutdown() gives active requests.
var restShutdownTimeout = 5 * time.Second

// serveFunc runs the accept loop. A variable so tests can hold Serve back and so
// force the ordering "shutdown() ran before Serve registered the listener".
var serveFunc = func(srv *http.Server, ln net.Listener) error { return srv.Serve(ln) }

// StartRESTServerSupervised starts the REST API and reports its health to the
// caller:
//
//   - Bind failures (address in use, invalid address, no permission) are
//     returned synchronously: the listener is created before this function
//     returns, so a nil error means the API is really accepting connections.
//   - If the server later terminates for any reason other than shutdown, the
//     cause is delivered once on the returned channel. The agent treats the API
//     as mandatory (the WebUI, `docker dso logs --api` and health probes depend on
//     it) and shuts down when it fires. The channel is never closed and never
//     receives a value after an intentional shutdown.
//   - The returned shutdown function is idempotent and also runs when ctx is
//     cancelled. Active requests are given up to 5 seconds to finish (graceful
//     Shutdown, never an immediate Close); the listening socket is closed before
//     shutdown() returns, even when the grace period expires.
func StartRESTServerSupervised(ctx context.Context, addr string, cache *agent.SecretCache, triggerEngine *agent.TriggerEngine, cfg *config.Config, logger *zap.Logger, reloader *watcher.ReloaderController) (func(), <-chan error, error) {
	// One Authenticator is the single source of truth for "is a bearer token
	// configured": the startup guards below, the legacy-open-mode decision in
	// buildAccessWiring and RESTServer.authenticate all consult it.
	authn := auth.NewAuthenticator()

	if bindsPublic(addr) && !authn.Enabled() {
		return nil, nil, fmt.Errorf(
			"refusing to start REST API on non-loopback address %q without authentication: "+
				"set DSO_AUTH_TOKEN, or bind the API to a loopback address (e.g. 127.0.0.1)", addr)
	}

	if token := authn.GetToken(); token != "" {
		if len(token) < minAuthTokenBytes {
			return nil, nil, fmt.Errorf(
				"DSO_AUTH_TOKEN is too short (%d bytes); minimum is %d bytes — use a random token of at least 16 characters",
				len(token), minAuthTokenBytes)
		}
		if len(token) > maxAuthTokenBytes {
			return nil, nil, fmt.Errorf(
				"DSO_AUTH_TOKEN exceeds maximum length (%d bytes); maximum is %d bytes",
				len(token), maxAuthTokenBytes)
		}
	}

	if err := validateWebhookConfig(cfg, logger); err != nil {
		return nil, nil, err
	}

	// Computed before anything is allocated so a bad webui.* setting fails
	// startup cleanly.
	access, err := buildAccessWiring(cfg, authn, addr, logger)
	if err != nil {
		return nil, nil, err
	}

	hub := NewHub(logger)
	go hub.Run(ctx)

	eventStore := NewEventStore(500, hub)

	// Phase 4.1: the alert evaluator subscribes at this exact point -- the
	// single live consumer of observability.EventStream -- so it only ever
	// sees newly-generated runtime events, never EventStore's
	// replay-on-startup history (replay populates eventStore.events
	// directly, bypassing this channel entirely; see eventstore.go). Its
	// Dispatcher is whatever TriggerEngine's already is (nil when
	// notifications aren't configured -- alert *state* is still tracked
	// and served via GET /api/alerts either way, only delivery is skipped).
	var alertCooldown time.Duration
	if cfg != nil {
		if d, err := time.ParseDuration(cfg.Notifications.AlertCooldown); err == nil {
			alertCooldown = d
		}
	}
	// Deliberately left as a nil interface (not assigned from a possibly-nil
	// *notify.Dispatcher) when notifications aren't configured -- see
	// alert.Dispatcher's doc comment for why the direct assignment form
	// would defeat NewEvaluator's nil check.
	var dispatcherForAlerts alert.Dispatcher
	if triggerEngine != nil && triggerEngine.Dispatcher != nil {
		dispatcherForAlerts = triggerEngine.Dispatcher
	}
	alertEvaluator := alert.NewEvaluator(dispatcherForAlerts, alertCooldown, logger)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case ev, ok := <-observability.EventStream:
				if !ok {
					return
				}
				eventStore.Add(ev)
				alertEvaluator.Evaluate(ev)
			}
		}
	}()

	restServer := &RESTServer{
		Cache:         cache,
		TriggerEngine: engineOrNil(triggerEngine),
		Config:        cfg,
		Logger:        logger,
		Hub:           hub,
		EventStore:    eventStore,
		Auth:          authn,
		Reloader:      reloader,
		Alerts:        alertEvaluator,
		// The journal directory the agent actually writes (not an assumed default),
		// shared by /api/recovery, /api/delivery and /readyz.
		RecoveryStateDir: triggerEngine.StateDir(),

		rotationBaseCtx: ctx,
	}
	restServer.applyAccessWiring(access)
	restServer.enforceCredentialPolicy(access, logger)
	// Establish webhook replay state and its restart floor now, before the
	// listener below accepts a single request (not lazily on the first webhook).
	restServer.initWebhookGuard(time.Now())

	// Rate-limit: 10 requests/second sustained, burst of 30.
	// This is generous for any legitimate DSO client while stopping floods.
	rl := newRateLimitMiddleware(10, 30)

	mux := http.NewServeMux()
	mux.Handle("/", rl.wrap(secureHeadersFor(restServer.requestIsHTTPS, restServer)))

	server := newRESTHTTPServer(addr, mux)

	logger.Info("Starting secure REST API server",
		zap.String("addr", addr),
		zap.Duration("read_timeout", server.ReadTimeout),
		zap.Duration("write_timeout", server.WriteTimeout))

	// Bind synchronously so address-in-use / invalid-address errors surface to
	// the caller instead of dying inside a goroutine.
	ln, err := listenFunc("tcp", addr)
	if err != nil {
		return nil, nil, fmt.Errorf("REST API cannot listen on %q: %w", addr, err)
	}

	failed := make(chan error, 1)
	done := make(chan struct{})
	grace := restShutdownTimeout // read once, synchronously (test seam)
	var stopOnce sync.Once
	shutdown := func() {
		stopOnce.Do(func() {
			close(done)
			shutdownCtx, cancel := context.WithTimeout(context.Background(), grace)
			defer cancel()
			if err := server.Shutdown(shutdownCtx); err != nil {
				// Typically the grace period ended with requests still running. The
				// listener is closed regardless (below), so no new connection is
				// accepted; the stragglers are not force-closed.
				logger.Error("REST API server shutdown error", zap.Error(err))
			}
			// The listener is owned by this function (it was created above), and
			// http.Server.Shutdown only closes listeners Serve has already
			// registered. Serve runs in its own goroutine, so when shutdown() wins
			// that race Shutdown closes nothing and Serve would close the socket a
			// moment AFTER we return. Close it here so the port is released before
			// shutdown() returns, in every ordering. Closing an already-closed
			// listener only returns an error, which is deliberately ignored: it is
			// neither a failure of the shutdown nor of the server.
			_ = ln.Close()
		})
	}

	serve := serveFunc // read once, synchronously: the goroutine must not touch the seam
	go func() {
		err := serve(server, ln)
		select {
		case <-done:
			return // intentional shutdown
		default:
		}
		if err == nil || errors.Is(err, http.ErrServerClosed) {
			// Closed without our shutdown (should not happen); still unexpected.
			err = errors.New("REST API server stopped unexpectedly")
		}
		logger.Error("REST API server failed", zap.Error(err))
		failed <- err
	}()

	// Shut down when the agent context ends, or exit quietly if shutdown was
	// already requested explicitly (no goroutine outlives the server).
	// #nosec G118 -- shutdown deliberately uses a fresh Background() timeout:
	// deriving it from the already-cancelled ctx would give Shutdown no grace period.
	go func() {
		select {
		case <-ctx.Done():
			shutdown()
		case <-done:
		}
	}()

	return shutdown, failed, nil
}

// resolveCookieSecure decides the Secure attribute for the WebUI session
// cookie from the configured webui.cookie_secure mode and the REST API bind
// address, once, at startup.
//
// "auto"/"" infers Secure from the bind address only: a public bind means
// Secure, a loopback bind means not Secure. The decision is NOT derived per
// request from the connection or from X-Forwarded-Proto, even when
// webui.trusted_proxies is configured. That setting does exist and is honoured
// elsewhere (login throttling and client-address resolution, and the HTTPS-only
// response headers via requestIsHTTPS), but it does not feed this decision.
//
// The inference can therefore be wrong in both directions: a loopback listener
// behind a TLS-terminating reverse proxy resolves to not Secure, and a public
// bind that is not behind TLS resolves to Secure, so the browser discards the
// cookie. TLS termination at a reverse proxy may require an explicit
// webui.cookie_secure ("always" or "never"). A non-empty warning is returned
// whenever auto mode resolves to Secure=true on a public bind, prompting the
// operator to pin an explicit mode instead of relying on a guess.
func resolveCookieSecure(mode string, addr string) (secure bool, warning string) {
	switch mode {
	case "always":
		return true, ""
	case "never":
		return false, ""
	default: // "auto" or unset
		secure = bindsPublic(addr)
		if secure {
			warning = "WebUI is bound to a public address with cookie_secure=auto, so the session cookie will require HTTPS. " +
				"If this deployment is NOT behind TLS (reverse proxy or direct TLS), logins will appear to succeed but the " +
				"browser will silently discard the session cookie. Set webui.cookie_secure explicitly to \"always\" (if " +
				"behind TLS) or \"never\" (plain HTTP only, not recommended) to silence this warning."
		}
		return secure, warning
	}
}

func bindsPublic(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "" {
		return true
	}
	ip := net.ParseIP(host)
	return ip == nil || !ip.IsLoopback()
}

// engineOrNil avoids storing a typed-nil *agent.TriggerEngine in the interface.
func engineOrNil(e *agent.TriggerEngine) RotationEngine {
	if e == nil {
		return nil
	}
	return e
}

// authPolicyView is the wire shape for GET /api/auth/policy: the session and login
// policy this server enforces, plus whether API-token authentication is configured.
// It carries no credential: the API token itself is never returned, only an HMAC-derived
// identifier (the same one the audit log uses for bearer actors).
type authPolicyView struct {
	ServerTime string `json:"server_time"`
	WebUI      struct {
		Enabled            bool   `json:"enabled"`
		IdleTimeoutSeconds int    `json:"idle_timeout_seconds"`
		MaxLifetimeSeconds int    `json:"max_lifetime_seconds"` // 0 = no absolute cap
		SessionCapacity    int    `json:"session_capacity"`
		ActiveSessions     int    `json:"active_sessions"`
		CookieName         string `json:"cookie_name"`
		CookieHTTPOnly     bool   `json:"cookie_http_only"`
		CookieSameSite     string `json:"cookie_same_site"`
		CookieSecure       bool   `json:"cookie_secure"`
		LoginMaxFailures   int    `json:"login_max_failures"`
		LoginWindowSeconds int    `json:"login_window_seconds"`
	} `json:"webui"`
	API struct {
		TokenConfigured  bool   `json:"token_configured"`
		TokenFingerprint string `json:"token_fingerprint,omitempty"`
	} `json:"api"`
}

// handleAuthPolicy reports the enforced authentication policy for display. Read-only,
// behind the normal authentication gate, never cached.
func (s *RESTServer) handleAuthPolicy(w http.ResponseWriter, r *http.Request) {
	var v authPolicyView
	if s.WebUIAuth != nil {
		p := s.WebUIAuth.Policy()
		v.ServerTime = s.WebUIAuth.Now().UTC().Format(time.RFC3339)
		v.WebUI.Enabled = true
		v.WebUI.IdleTimeoutSeconds = int(p.IdleTimeout.Seconds())
		v.WebUI.MaxLifetimeSeconds = int(p.MaxLifetime.Seconds())
		v.WebUI.SessionCapacity = p.Capacity
		v.WebUI.ActiveSessions = s.WebUIAuth.ActiveCount()
		v.WebUI.CookieName = webuiauth.CookieName
		v.WebUI.CookieHTTPOnly = true
		v.WebUI.CookieSameSite = "Strict"
		v.WebUI.CookieSecure = p.Secure
		v.WebUI.LoginMaxFailures = p.MaxLoginFailures
		v.WebUI.LoginWindowSeconds = int(p.LoginFailureWindow.Seconds())
	} else {
		v.ServerTime = time.Now().UTC().Format(time.RFC3339)
	}
	if s.Auth != nil {
		if tok := s.Auth.GetToken(); tok != "" {
			v.API.TokenConfigured = true
			v.API.TokenFingerprint = tokenFingerprint(tok)
		}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		s.Logger.Error("Failed to encode auth policy response", zap.Error(err))
	}
}

// authActivityEvents are the ledger events the Access page's activity list shows.
// Authorization records (auth_authorization) are deliberately NOT listed: they are permissions, not logins.
var authActivityEvents = []string{auditAuthLoginEvent, audit.OutcomeEvent, auditAuthLogoutEvent, auditSessionRevokeEvent, auditSessionsRevokeEvent, auditEmergencyAccessRemovalEvent}

// presentAuthActivity shows a committed session outcome as the completed login it is, in the shape the page
// already understands, and a later response failure (the session was revoked) with its own status. Every other
// outcome is not a login and is left to the export. The ledger records are not changed.
func presentAuthActivity(in []audit.AuthEvent) []audit.AuthEvent {
	out := make([]audit.AuthEvent, 0, len(in))
	for _, e := range in {
		if e.Event == audit.OutcomeEvent {
			switch e.Status {
			case audit.OutcomeSessionCommitted:
				e.Event, e.Status = auditAuthLoginEvent, "success"
			case audit.OutcomeResponseFailed: // committed, then revoked: shown as such, never hidden
				e.Event = auditAuthLoginEvent
			default:
				continue
			}
		}
		out = append(out, e)
	}
	return out
}

const defaultAuthActivityLimit = 25

// handleAuthActivity serves a bounded page of authentication events from the durable
// audit ledger (the same file /api/audit/export verifies; there is no second store).
//
//	GET /api/audit/auth-activity?limit=N&before_seq=S
//
// limit is 1..audit.MaxActivityPage (default 25). before_seq is an optional cursor: only
// events with a smaller ledger sequence are returned, newest first, so a page's
// next_before_seq continues exactly where it stopped. Only seq, time, event, actor and
// status are returned; never hashes, provider, secret name or container id. The ledger is
// verified before anything is served (incrementally, see audit.ActivityReader); a chain
// failure is a 500 with no detail beyond that fact, as for the export.
func (s *RESTServer) handleAuthActivity(w http.ResponseWriter, r *http.Request) {
	path := audit.DurablePath()
	if path == "" {
		http.Error(w, "Durable audit is not enabled", http.StatusServiceUnavailable)
		return
	}
	q := r.URL.Query()
	limit := defaultAuthActivityLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > audit.MaxActivityPage {
			http.Error(w, "Bad Request: limit must be between 1 and "+strconv.Itoa(audit.MaxActivityPage), http.StatusBadRequest)
			return
		}
		limit = n
	}
	var before uint64
	if q.Has("before_seq") {
		n, err := strconv.ParseUint(q.Get("before_seq"), 10, 64)
		if err != nil || n == 0 {
			http.Error(w, "Bad Request: before_seq must be a positive integer", http.StatusBadRequest)
			return
		}
		before = n
	}
	page, err := audit.SharedActivityReader(path, authActivityEvents).Page(limit, before)
	if err != nil {
		if errors.Is(err, audit.ErrChain) {
			s.Logger.Error("Authentication activity refused: chain verification failed", zap.Error(err))
			http.Error(w, "Audit chain verification failed", http.StatusInternalServerError)
			return
		}
		s.Logger.Error("Authentication activity unavailable", zap.Error(err))
		http.Error(w, "Audit trail unavailable", http.StatusInternalServerError)
		return
	}
	page.Events = presentAuthActivity(page.Events)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(w).Encode(page); err != nil {
		s.Logger.Error("Failed to encode authentication activity", zap.Error(err))
	}
}
