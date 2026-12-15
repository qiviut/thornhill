// Package gateway is the HTTP face: the SDP signaling relay (the single
// API key never leaves the server), the browser control WebSocket, an SSE
// mirror of the bus, Hermes hook ingestion, and static assets.
package gateway

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"

	"thornhill/internal/buildinfo"
	"thornhill/internal/config"
	"thornhill/internal/desk"
	"thornhill/internal/events"
	"thornhill/internal/notify"
	"thornhill/internal/openairt"
	"thornhill/internal/store"
)

// Store is the slice of the persistence layer the gateway (and the desks
// it spawns) need. *store.Store satisfies it; tests use a fake.
type Store interface {
	desk.Summaries
	UsageTodayUSD(ctx context.Context) (float64, error)
}

type pushStore interface {
	UpsertPushSubscription(ctx context.Context, sub store.PushSubscription) error
	DeletePushSubscription(ctx context.Context, endpoint string) error
}

type Gateway struct {
	Cfg        *config.Config
	Bus        *events.Bus
	Store      Store
	Dispatcher desk.Dispatcher
	Hooks      http.HandlerFunc
	Log        *slog.Logger
	Upstream   string // override in tests; default https://api.openai.com

	mu       sync.Mutex
	deskStop context.CancelFunc
	current  *desk.Desk
	deskID   string // local generation, never a provider ID or authorization credential
	deskWG   sync.WaitGroup
	closing  bool
	snapshot deskSnapshot

	// deskLaunch overrides desk startup in tests; nil means g.startDesk.
	deskLaunch func(sessionID string) string
}

func (g *Gateway) upstream() string {
	if g.Upstream != "" {
		return g.Upstream
	}
	if g.Cfg != nil && g.Cfg.OpenAIBaseURL != "" {
		return strings.TrimRight(g.Cfg.OpenAIBaseURL, "/")
	}
	return "https://api.openai.com"
}

// originAllowed admits non-browser clients (no Origin header), exact same-origin
// browser requests, and explicitly configured development origins. The normal
// production UI is same-origin, so its secure default is no extra configuration.
func (g *Gateway) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	candidateOrigin, candidateHost, ok := canonicalBrowserOrigin(origin)
	if !ok {
		return false
	}
	requestOrigin, ok := canonicalRequestOrigin(r)
	if ok && candidateOrigin == requestOrigin {
		return true
	}
	for _, pattern := range g.Cfg.AllowedOrigins {
		pattern = strings.ToLower(pattern)
		candidate := candidateHost
		if strings.Contains(pattern, "://") {
			candidate = candidateOrigin
		}
		if matched, err := path.Match(pattern, candidate); err == nil && matched {
			return true
		}
	}
	return false
}

func browserSameOrigin(r *http.Request) bool {
	candidateOrigin, _, ok := canonicalBrowserOrigin(r.Header.Get("Origin"))
	if !ok {
		return false
	}
	requestOrigin, ok := canonicalRequestOrigin(r)
	return ok && candidateOrigin == requestOrigin
}

func canonicalBrowserOrigin(origin string) (string, string, bool) {
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.User != nil || u.Opaque != "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", "", false
	}
	canonical, ok := canonicalHTTPOrigin(u.Scheme, u.Host)
	return canonical, strings.ToLower(u.Host), ok
}

func canonicalRequestOrigin(r *http.Request) (string, bool) {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if forwarded := trustedForwardedProto(r); forwarded != "" {
		scheme = forwarded
	}
	return canonicalHTTPOrigin(scheme, r.Host)
}

// trustedForwardedProto honors proxy metadata only on the documented local
// Tailscale Serve hop. A direct remote peer cannot redefine its request origin.
func trustedForwardedProto(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return ""
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return ""
	}
	forwarded := strings.ToLower(strings.TrimSpace(strings.Split(r.Header.Get("X-Forwarded-Proto"), ",")[0]))
	if forwarded != "http" && forwarded != "https" {
		return ""
	}
	return forwarded
}

func canonicalHTTPOrigin(scheme, hostport string) (string, bool) {
	scheme = strings.ToLower(strings.TrimSpace(scheme))
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	u, err := url.Parse(scheme + "://" + hostport)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return "", false
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return "", false
	}
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if port != "" {
		host = net.JoinHostPort(host, port)
	} else if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	return scheme + "://" + host, true
}

// routeSecurity makes every HTTP surface state its expected principal and actual
// enforcement boundary next to the registration that grants access. These fields
// are documentation, not middleware: the supported deployment intentionally uses
// operator-only Tailnet reachability as identity. routes_test.go renders the same
// records into docs/security-model.md so a new route cannot silently skip review.
type routeSecurity struct {
	Pattern   string
	Caller    string
	Boundary  string
	Data      string
	Authority string
}

type routeSpec struct {
	Security routeSecurity
	Handler  http.Handler
}

func (g *Gateway) routeSpecs() []routeSpec {
	return []routeSpec{
		{
			Security: routeSecurity{
				Pattern: "GET /api/status", Caller: "Tailnet-admitted observer",
				Boundary: "Tailnet perimeter", Data: "Health and exact source revision", Authority: "Read-only",
			},
			Handler: http.HandlerFunc(g.handleStatus),
		},
		{
			Security: routeSecurity{
				Pattern: "GET /api/push/config", Caller: "Operator browser",
				Boundary: "Tailnet perimeter", Data: "Push enablement and public VAPID key", Authority: "Read-only",
			},
			Handler: http.HandlerFunc(g.handlePushConfig),
		},
		{
			Security: routeSecurity{
				Pattern: "POST /api/push/subscriptions", Caller: "Operator browser",
				Boundary: "Tailnet plus exact same browser origin", Data: "Push endpoint and capability keys",
				Authority: "Create or replace a notification capability",
			},
			Handler: http.HandlerFunc(g.handlePushSubscription),
		},
		{
			Security: routeSecurity{
				Pattern: "DELETE /api/push/subscriptions", Caller: "Operator browser",
				Boundary: "Tailnet plus exact same browser origin", Data: "Push endpoint capability",
				Authority: "Revoke a notification capability",
			},
			Handler: http.HandlerFunc(g.handlePushSubscription),
		},
		{
			Security: routeSecurity{
				Pattern: "POST /offer", Caller: "Operator browser or deliberate non-browser client",
				Boundary: "Tailnet plus browser Origin policy; no-Origin clients accepted",
				Data:     "SDP, desk ID, and current spend admission state", Authority: "Create a billable provider call and replace the active desk",
			},
			Handler: http.HandlerFunc(g.handleOffer),
		},
		{
			Security: routeSecurity{
				Pattern: "GET /ws", Caller: "Operator browser or deliberate non-browser client",
				Boundary: "Tailnet plus browser Origin policy; no-Origin clients accepted",
				Data:     "Recent events, transcripts, jobs, briefings, desk ID, and client state", Authority: "Inject operator intent, acknowledge briefings, and control the active desk",
			},
			Handler: http.HandlerFunc(g.handleWS),
		},
		{
			Security: routeSecurity{
				Pattern: "GET /events", Caller: "Tailnet-admitted observer",
				Boundary: "Tailnet perimeter", Data: "Recent and live events, including transcripts, job state, desk ID, and briefings",
				Authority: "Read-only observation",
			},
			Handler: http.HandlerFunc(g.handleSSE),
		},
		{
			Security: routeSecurity{
				Pattern: "POST /hooks/hermes", Caller: "Server-side hook or cron producer",
				Boundary: "Tailnet plus cross-origin browser rejection; no-Origin clients accepted",
				Data:     "Size-bounded producer JSON", Authority: "Append non-authoritative hook telemetry",
			},
			Handler: http.HandlerFunc(g.guardHooks(g.Hooks)),
		},
		{
			Security: routeSecurity{
				Pattern: "GET /audio/prebaked/", Caller: "Operator browser",
				Boundary: "Tailnet perimeter", Data: "Prebaked public application audio", Authority: "Read-only",
			},
			Handler: http.StripPrefix("/audio/prebaked/", http.FileServer(http.Dir(g.Cfg.PrebakeDir))),
		},
		{
			Security: routeSecurity{
				Pattern: "GET /", Caller: "Operator browser",
				Boundary: "Tailnet perimeter", Data: "Static application shell and assets", Authority: "Read-only",
			},
			Handler: staticHandler(g.Cfg.StaticDir),
		},
	}
}

func (g *Gateway) Routes() http.Handler {
	mux := http.NewServeMux()
	for _, route := range g.routeSpecs() {
		mux.Handle(route.Security.Pattern, route.Handler)
	}
	return withLogging(withSecurityHeaders(mux), g.Log)
}

// contentSecurityPolicy is deliberately strict because every resource Thornhill's
// UI needs is same-origin: the bundle and stylesheet, the manifest, icons,
// prebaked audio, /offer, and the control WebSocket. Live call audio arrives as a
// WebRTC MediaStream attached via srcObject, which no fetch directive governs, and
// RTCPeerConnection is constructed without ICE servers, so no external host is
// contacted from the page. There is no XSS sink today — the UI holds no innerHTML,
// dangerouslySetInnerHTML, or eval, and React escapes the untrusted agent text it
// renders — so this is defence in depth for a page that displays agent output and
// authority requests. frame-ancestors additionally denies framing the ring and
// approval controls, which is a clickjacking target a tailnet perimeter does not
// address: the operator's own browser can always reach a tailnet address.
const contentSecurityPolicy = "default-src 'self'; " +
	"script-src 'self'; " +
	"style-src 'self'; " +
	"img-src 'self' data:; " +
	"media-src 'self' blob:; " +
	"connect-src 'self'; " +
	"manifest-src 'self'; " +
	"worker-src 'self'; " +
	"font-src 'self'; " +
	"base-uri 'none'; " +
	"form-action 'none'; " +
	"object-src 'none'; " +
	"frame-ancestors 'none'"

func withSecurityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		header := w.Header()
		header.Set("Content-Security-Policy", contentSecurityPolicy)
		// Prebaked audio and the SDP answer are served with explicit content types;
		// never let a browser sniff its way to a different interpretation.
		header.Set("X-Content-Type-Options", "nosniff")
		header.Set("Referrer-Policy", "no-referrer")
		// The tailnet name and any job identifiers in a URL are not the business of
		// a cross-origin navigation target, and nothing here needs these features.
		header.Set("Permissions-Policy", "camera=(), geolocation=(), payment=(), usb=()")
		next.ServeHTTP(w, r)
	})
}

// guardHooks rejects browser-originated hook posts. Hermes and other server-side
// callers send no Origin and are unaffected; the tailnet is still the perimeter
// for them. A page the operator visits, however, can reach a tailnet address, and
// a simple-content-type POST needs no preflight — so without this a third-party
// site could inject bus events and grow the durable event log. Same-origin
// browser writes stay allowed so the UI could post hooks during development.
func (g *Gateway) guardHooks(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" && !browserSameOrigin(r) {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
		next(w, r)
	}
}

const immutableAssetCacheControl = "public, max-age=31536000, immutable"

// staticHandler compresses only Vite's text assets. Audio may already be
// compressed and can need byte ranges, so it stays on its dedicated identity
// handler above. Cache policy is injected only after FileServer chooses a
// successful response, so a transient missing asset cannot be held for a year.
func staticHandler(dir string) http.Handler {
	files := http.FileServer(http.Dir(dir))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/assets/") {
			// The HTML document names content-hashed assets. Revalidate it so a
			// deploy points browsers at the next asset generation promptly.
			if r.URL.Path == "/" || r.URL.Path == "/index.html" {
				w.Header().Set("Cache-Control", "no-cache")
			}
			files.ServeHTTP(w, r)
			return
		}

		cw := &cachedAssetWriter{ResponseWriter: w, gzip: acceptsGzipAsset(r)}
		files.ServeHTTP(cw, r)
		_ = cw.Close()
	})
}

func acceptsGzipAsset(r *http.Request) bool {
	if r.Method != http.MethodGet || r.Header.Get("Range") != "" {
		return false
	}
	switch strings.ToLower(path.Ext(r.URL.Path)) {
	case ".css", ".js", ".json", ".svg":
	default:
		return false
	}
	for _, token := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		coding, params, _ := strings.Cut(strings.TrimSpace(token), ";")
		if !strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			continue
		}
		for _, param := range strings.Split(params, ";") {
			key, value, ok := strings.Cut(strings.TrimSpace(param), "=")
			if !ok || !strings.EqualFold(strings.TrimSpace(key), "q") {
				continue
			}
			quality, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return err == nil && quality > 0
		}
		return true
	}
	return false
}

type cachedAssetWriter struct {
	http.ResponseWriter
	gzip        bool
	gzipWriter  *gzip.Writer
	wroteHeader bool
}

func (w *cachedAssetWriter) WriteHeader(status int) {
	if w.wroteHeader {
		return
	}
	// Cache only a representation FileServer accepted. Vary keeps compressed
	// and identity responses distinct in shared and browser caches.
	if (status >= http.StatusOK && status < http.StatusMultipleChoices) || status == http.StatusNotModified {
		w.Header().Set("Cache-Control", immutableAssetCacheControl)
		w.Header().Add("Vary", "Accept-Encoding")
	}
	if w.gzip && status >= http.StatusOK && status < http.StatusMultipleChoices {
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Del("Content-Length")
	} else {
		w.gzip = false
	}
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(status)
}

func (w *cachedAssetWriter) Write(p []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	if !w.gzip {
		return w.ResponseWriter.Write(p)
	}
	if w.gzipWriter == nil {
		w.gzipWriter = gzip.NewWriter(w.ResponseWriter)
	}
	return w.gzipWriter.Write(p)
}

func (w *cachedAssetWriter) Close() error {
	if !w.gzip {
		return nil
	}
	if w.gzipWriter == nil {
		w.gzipWriter = gzip.NewWriter(w.ResponseWriter)
	}
	return w.gzipWriter.Close()
}

func (g *Gateway) handleStatus(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	status := "ok"
	if !buildinfo.Valid() {
		status = "unversioned"
	}
	if err := json.NewEncoder(w).Encode(map[string]any{
		"status":        status,
		"source_commit": buildinfo.Commit,
		"versioned":     buildinfo.Valid(),
	}); err != nil {
		g.Log.Error("write status", "err", err)
	}
}

type pushSubscriptionRequest struct {
	Endpoint string `json:"endpoint"`
	Keys     struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
}

func (g *Gateway) handlePushConfig(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	enabled := g.Cfg != nil && g.Cfg.PushVAPIDPublicKey != "" && g.Cfg.PushVAPIDPrivateKey != ""
	publicKey := ""
	if enabled {
		publicKey = g.Cfg.PushVAPIDPublicKey
	}
	if err := json.NewEncoder(w).Encode(map[string]any{"enabled": enabled, "public_key": publicKey}); err != nil {
		g.Log.Error("write push config", "err", err)
	}
}

func (g *Gateway) handlePushSubscription(w http.ResponseWriter, r *http.Request) {
	if !browserSameOrigin(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	st, ok := g.Store.(pushStore)
	if !ok {
		http.Error(w, "push storage unavailable", http.StatusServiceUnavailable)
		return
	}
	if r.Method != http.MethodDelete && (g.Cfg == nil || g.Cfg.PushVAPIDPublicKey == "" || g.Cfg.PushVAPIDPrivateKey == "") {
		http.Error(w, "push notifications are disabled", http.StatusServiceUnavailable)
		return
	}
	defer r.Body.Close()
	r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	var input pushSubscriptionRequest
	if err := decoder.Decode(&input); err != nil {
		http.Error(w, "invalid push subscription", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		http.Error(w, "invalid push subscription", http.StatusBadRequest)
		return
	}
	if err := validatePushEndpoint(input.Endpoint); err != nil {
		http.Error(w, "invalid push subscription endpoint", http.StatusBadRequest)
		return
	}
	if r.Method == http.MethodDelete {
		if err := st.DeletePushSubscription(r.Context(), input.Endpoint); err != nil {
			g.Log.Warn("push subscription delete failed", "err", err)
			http.Error(w, "subscription storage failed", http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	if err := validatePushKeys(input.Keys.P256DH, input.Keys.Auth); err != nil {
		http.Error(w, "invalid push subscription keys", http.StatusBadRequest)
		return
	}
	if err := st.UpsertPushSubscription(r.Context(), store.PushSubscription{
		Endpoint: input.Endpoint, P256DH: input.Keys.P256DH, Auth: input.Keys.Auth,
	}); err != nil {
		g.Log.Warn("push subscription store failed", "err", err)
		http.Error(w, "subscription storage failed", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validatePushEndpoint(raw string) error {
	if len(raw) == 0 || len(raw) > 4096 {
		return errors.New("endpoint length")
	}
	endpoint, err := url.Parse(raw)
	if err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.Fragment != "" {
		return errors.New("endpoint must be an absolute HTTPS URL without userinfo or fragment")
	}
	host := strings.TrimSuffix(strings.ToLower(endpoint.Hostname()), ".")
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errors.New("endpoint host must be public")
	}
	if ip := net.ParseIP(host); ip != nil && !notify.IsPublicPushIP(ip) {
		return errors.New("endpoint address must be public")
	}
	return nil
}

func validatePushKeys(p256dh, auth string) error {
	public, err := base64.RawURLEncoding.DecodeString(p256dh)
	if err != nil {
		return err
	}
	if _, err := ecdh.P256().NewPublicKey(public); err != nil {
		return err
	}
	authSecret, err := base64.RawURLEncoding.DecodeString(auth)
	if err != nil {
		return err
	}
	if len(authSecret) != 16 {
		return errors.New("auth secret must be 16 bytes")
	}
	return nil
}

func withLogging(next http.Handler, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		if r.URL.Path != "/events" { // SSE would log once per connection lifetime anyway
			log.Debug("http", "method", r.Method, "path", r.URL.Path, "dur", time.Since(start))
		}
	})
}

const maxSignalingBytes = 1 << 20

// Keep the browser-facing exchange SDP-only. The gateway owns the Live
// configuration, session ID, and authorization for the sideband.
func (g *Gateway) handleOffer(w http.ResponseWriter, r *http.Request) {
	defer r.Body.Close()
	if !g.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	g.mu.Lock()
	closing := g.closing
	g.mu.Unlock()
	if closing {
		http.Error(w, "desk shutting down", http.StatusServiceUnavailable)
		return
	}
	offer, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSignalingBytes))
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		http.Error(w, "SDP offer too large", http.StatusRequestEntityTooLarge)
		return
	}
	if err != nil || !validSDP(string(offer)) {
		http.Error(w, "invalid SDP offer", http.StatusBadRequest)
		return
	}

	// The breaker admits the call when the ledger cannot be read: a database
	// hiccup should not be able to silence the desk, which is the one channel the
	// operator has for noticing and fixing that hiccup. It is the sole deliberate
	// fail-open in this service, so it is never silent — losing a spend guard is
	// announced on the error bus and logged rather than inferred from a $0 read.
	switch usd, err := g.Store.UsageTodayUSD(r.Context()); {
	case err != nil:
		g.Log.Warn("daily budget breaker could not be evaluated; admitting the call", "err", err)
		g.Bus.Publish(events.KindErrorVoice, "", map[string]string{
			"message": "daily spend check unavailable; the budget breaker is not enforcing",
		})
	case usd >= g.Cfg.DailyBudgetUSD:
		g.Bus.Publish(events.KindErrorVoice, "", map[string]string{"message": "daily budget reached", "play": "budget_tripped"})
		http.Error(w, "daily budget reached", http.StatusTooManyRequests)
		return
	}

	body, err := json.Marshal(map[string]any{
		"session":   desk.LiveSession(g.Cfg.LiveModel, g.Cfg.Voice, g.Cfg.ReasoningModel),
		"transport": map[string]string{"type": "webrtc", "sdp": string(offer)},
	})
	if err != nil {
		http.Error(w, "invalid session configuration", http.StatusInternalServerError)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost,
		g.upstream()+"/v1/live/sessions", bytes.NewReader(body))
	if err != nil {
		http.Error(w, "invalid provider configuration", http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.Cfg.OpenAIKey)
	req.Header.Set("OpenAI-Safety-Identifier", g.Cfg.SafetyID)

	// A redirect could replay a billable request or disclose the offer.
	client := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	resp, err := client.Do(req)
	if err != nil {
		if r.Context().Err() == nil {
			g.voiceDown("Live session provider unreachable")
			http.Error(w, "upstream unreachable", http.StatusBadGateway)
		}
		return
	}
	defer resp.Body.Close()
	// Never forward a provider error body into the browser or retained bus.
	if resp.StatusCode != http.StatusCreated {
		g.voiceDown(fmt.Sprintf("Live session creation failed (HTTP %d)", resp.StatusCode))
		http.Error(w, "upstream error", http.StatusBadGateway)
		return
	}
	var answer struct {
		Session struct {
			ID string `json:"id"`
		} `json:"session"`
		Transport struct {
			Type string `json:"type"`
			SDP  string `json:"sdp"`
		} `json:"transport"`
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxSignalingBytes+1))
	if err != nil || len(raw) > maxSignalingBytes || !utf8.Valid(raw) || json.Unmarshal(raw, &answer) != nil ||
		!openairt.ValidSessionID(answer.Session.ID) || answer.Transport.Type != "webrtc" || !validSDP(answer.Transport.SDP) {
		g.voiceDown("Invalid Live session response")
		http.Error(w, "invalid upstream session", http.StatusBadGateway)
		return
	}
	if r.Context().Err() != nil {
		return
	}

	launch := g.deskLaunch
	if launch == nil {
		launch = g.startDesk
	}
	deskID := launch(answer.Session.ID)
	if deskID == "" {
		http.Error(w, "desk shutting down", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("X-Thornhill-Desk-ID", deskID)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/sdp")
	_, _ = io.WriteString(w, answer.Transport.SDP)
}

// Check the SDP envelope without reformatting the negotiated media lines.
func validSDP(s string) bool {
	version, rest, ok := strings.Cut(s, "\n")
	return ok && (version == "v=0" || version == "v=0\r") && strings.TrimSpace(rest) != "" &&
		utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

func (g *Gateway) startDesk(sessionID string) string {
	g.mu.Lock()
	if g.closing {
		g.mu.Unlock()
		return ""
	}
	if g.deskStop != nil {
		g.deskStop() // single user: a new call supersedes the old desk
	}
	dctx, cancel := context.WithCancel(context.Background())
	g.deskStop = cancel
	var d *desk.Desk
	d = desk.New(desk.Deps{
		APIKey:     g.Cfg.OpenAIKey,
		LiveWSURL:  g.Cfg.OpenAILiveWSURL,
		SafetyID:   g.Cfg.SafetyID,
		Dispatcher: g.Dispatcher,
		Store:      g.Store,
		Bus:        g.Bus,
		Log:        g.Log.With("comp", "desk"),
		FSMConfig:  desk.DefaultFSMConfig(g.Cfg.QuietAfter, g.Cfg.ParkAfter, g.Cfg.RolloverAt),
		PublishState: func(state desk.State, reason string) {
			g.publishDeskState(d, state, reason)
		},
		PublishBriefing: func(kind string, payload any) {
			g.publishBriefing(d, kind, payload)
		},
	})
	deskID := store.NewULID()
	g.current, g.deskID = d, deskID
	// No replay of the superseded session while its replacement dials.
	g.snapshot = deskSnapshot{through: g.snapshot.through}
	g.deskWG.Add(1)
	g.mu.Unlock()

	go func() {
		defer g.deskWG.Done()
		defer cancel()
		reason, err := d.Run(dctx, sessionID)
		g.mu.Lock()
		defer g.mu.Unlock()
		if g.current != d {
			return
		}
		switch {
		case err == nil:
			g.Log.Info("desk parked", "reason", reason)
		case errors.Is(err, context.Canceled):
			g.Log.Debug("desk cancelled", "reason", reason)
		default:
			g.Log.Warn("desk ended with error", "reason", reason, "err", err)
			g.voiceDown("Live session disconnected")
		}
		// Sideband startup can fail before Run has published any state.
		// Release the browser's WebRTC resources even in this case.
		if !g.snapshot.parked {
			g.publishStateLocked(desk.StateParked, string(desk.ParkDisconnect))
		}
		g.current, g.deskID = nil, ""
		g.deskStop = nil
	}()
	return deskID
}

// Shutdown prevents new desks, cancels the active generation, and waits for
// every superseded Desk goroutine before shared River/store dependencies close.
func (g *Gateway) Shutdown(ctx context.Context) error {
	g.mu.Lock()
	g.closing = true
	stop := g.deskStop
	g.mu.Unlock()
	if stop != nil {
		stop()
	}
	done := make(chan struct{})
	go func() {
		g.deskWG.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Keep the current session and briefing even when job activity rotates them
// out of the replay buffer. These immutable bus events retain their sequence
// numbers so reconnecting clients can deduplicate them.
type deskSnapshot struct {
	state, briefing events.Event
	through         int64
	parked          bool
}

func (s deskSnapshot) supersedes(e events.Event) bool {
	return e.Seq <= s.through && (e.Kind == events.KindSessionState ||
		e.Kind == events.KindBriefingPending || e.Kind == events.KindBriefingAcknowledged)
}

func (g *Gateway) publishBriefing(d *desk.Desk, kind string, payload any) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.current != d || g.snapshot.parked {
		return
	}
	g.snapshot.briefing = g.Bus.Publish(kind, "", payload)
	g.snapshot.through = g.snapshot.briefing.Seq
}

func (g *Gateway) publishStateLocked(state desk.State, reason string) {
	g.snapshot.state = g.Bus.PublishSync(events.KindSessionState, "", map[string]string{
		"state": string(state), "reason": reason, "desk_id": g.deskID,
	})
	g.snapshot.through = g.snapshot.state.Seq
	g.snapshot.parked = state == desk.StateParked
	if g.snapshot.parked {
		g.snapshot.briefing = events.Event{}
	}
}

func (g *Gateway) publishDeskState(d *desk.Desk, state desk.State, reason string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	// Keep the current-generation check and publication in the same critical
	// section. Otherwise a replacement Desk can publish LIVE after the check
	// and then be torn down by the old Desk's stale PARKED event.
	if g.current == d {
		g.publishStateLocked(state, reason)
	}
}

func (g *Gateway) voiceDown(msg string) {
	g.Log.Warn("voice down", "msg", msg)
	g.Bus.Publish(events.KindErrorVoice, "", map[string]string{"message": msg, "play": "voice_down"})
}

// --- control WebSocket ---

type clientMsg struct {
	Type   string `json:"type"` // state|text|park|briefing_ack
	ID     string `json:"id"`
	DeskID string `json:"desk_id"`
	Muted  bool   `json:"muted"`
	Hidden bool   `json:"hidden"`
	Text   string `json:"text"`
}

func (g *Gateway) handleWS(w http.ResponseWriter, r *http.Request) {
	if !g.originAllowed(r) {
		http.Error(w, "origin not allowed", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		// The request host is accepted by default. ALLOWED_ORIGINS can add
		// an explicit Vite development origin without opening CSWSH broadly.
		OriginPatterns: g.Cfg.AllowedOrigins,
	})
	if err != nil {
		g.Log.Warn("ws accept failed", "err", err)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer conn.Close(websocket.StatusNormalClosure, "bye")
	g.Log.Info("control ws connected", "remote", r.RemoteAddr)

	// Writer: bus events (with replay) + heartbeat.
	go func() {
		// Take the snapshot and subscribe under the same fence as publication.
		// Writes happen after unlocking so a slow browser cannot block the Desk.
		g.mu.Lock()
		snapshot := g.snapshot
		evs := g.Bus.Subscribe(ctx, true)
		g.mu.Unlock()
		hb := time.NewTicker(5 * time.Second)
		defer hb.Stop()
		write := func(v any) bool {
			data, err := json.Marshal(v)
			if err != nil {
				return true
			}
			wctx, wcancel := context.WithTimeout(ctx, 5*time.Second)
			werr := conn.Write(wctx, websocket.MessageText, data)
			wcancel()
			return werr == nil
		}
		for _, e := range []events.Event{snapshot.state, snapshot.briefing} {
			if e.Seq != 0 && !write(map[string]any{"type": "event", "event": e}) {
				cancel()
				return
			}
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-hb.C:
				if !write(map[string]string{"type": "hb"}) {
					cancel()
					return
				}
			case e, ok := <-evs:
				if !ok {
					return
				}
				if snapshot.supersedes(e) {
					continue
				}
				if !write(map[string]any{"type": "event", "event": e}) {
					cancel()
					return
				}
			}
		}
	}()

	// Reader: client state and text fallback.
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			g.Log.Debug("control ws closed", "err", err)
			return
		}
		if kind != websocket.MessageText {
			continue
		}
		var m clientMsg
		if err := json.Unmarshal(data, &m); err != nil {
			g.Log.Debug("bad ws message", "err", err)
			continue
		}
		// A tab can retain an old microphone, receipt, or delayed control
		// message across a handoff. Bind the command to the desk it observed.
		g.mu.Lock()
		d := g.current
		matches := m.DeskID != "" && m.DeskID == g.deskID
		g.mu.Unlock()
		if d == nil || !matches {
			continue
		}
		switch m.Type {
		case "state":
			d.SetClientState(m.Muted, m.Hidden)
		case "text":
			d.InjectUserText(m.Text)
		case "briefing_ack":
			if len(m.ID) <= 512 && strings.TrimSpace(m.ID) != "" {
				d.AcknowledgeBriefing(m.ID)
			}
		case "park":
			d.RequestPark()
		}
	}
}

// --- SSE mirror (debugging, curl-ability) ---

func (g *Gateway) handleSSE(w http.ResponseWriter, r *http.Request) {
	fl, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flush", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	evs := g.Bus.Subscribe(r.Context(), true)
	for e := range evs {
		data, err := json.Marshal(e)
		if err != nil {
			continue
		}
		fmt.Fprintf(w, "data: %s\n\n", data)
		fl.Flush()
	}
}
