package gateway

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"thornhill/internal/config"
	"thornhill/internal/dummyopenai"
	"thornhill/internal/events"
	"thornhill/internal/store"
)

type nullWriter struct{}

func (nullWriter) Write(p []byte) (int, error) { return len(p), nil }

func quietLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(nullWriter{}, &slog.HandlerOptions{Level: slog.LevelError}))
}

type fakeStore struct{ usd float64 }

func (f fakeStore) GetSummary(context.Context, string) (string, time.Time, error) {
	return "", time.Time{}, nil
}
func (f fakeStore) SaveSummary(context.Context, string, string) error { return nil }
func (f fakeStore) AddUsage(context.Context, string, int64, int64, float64) error {
	return nil
}
func (f fakeStore) UsageTodayUSD(context.Context) (float64, error) { return f.usd, nil }

func newTestGateway(t *testing.T, upstream string, usd float64, launched *string) *Gateway {
	t.Helper()
	g := &Gateway{
		Cfg: &config.Config{
			OpenAIKey: "sk-test", LiveModel: "gpt-live-1.2", ReasoningModel: "gpt-6.3-astra", Voice: "marin",
			SafetyID: "thornhill-admin", DailyBudgetUSD: 25,
			PrebakeDir: t.TempDir(), StaticDir: t.TempDir(),
		},
		Bus:      events.NewBus(nil, quietLog()),
		Store:    fakeStore{usd: usd},
		Hooks:    func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) },
		Log:      quietLog(),
		Upstream: upstream,
	}
	if launched != nil {
		g.deskLaunch = func(sessionID string) string {
			*launched = sessionID
			return store.NewULID()
		}
	}
	return g
}

func TestOfferRelayContract(t *testing.T) {
	const offer = "v=0\r\no=offer-sdp\r\n"
	const answer = "v=0\r\no=answer-sdp\r\n"
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.RequestURI() != "/v1/live/sessions" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer sk-test" ||
			r.Header.Get("OpenAI-Safety-Identifier") != "thornhill-admin" ||
			r.Header.Get("Content-Type") != "application/json" {
			t.Error("Live session creation missing required headers")
		}
		var payload struct {
			Session struct {
				Model        string `json:"model"`
				Store        *bool  `json:"store"`
				Instructions string `json:"instructions"`
				Audio        struct {
					Format json.RawMessage `json:"format"`
					Output struct {
						Voice string `json:"voice"`
					} `json:"output"`
				} `json:"audio"`
				Client struct {
					DataChannel struct {
						AllowedClientEvents []string          `json:"allowed_client_events"`
						AllowedServerEvents []json.RawMessage `json:"allowed_server_events"`
					} `json:"data_channel"`
				} `json:"client"`
				Delegation struct {
					Type      string `json:"type"`
					Responses struct {
						Model string            `json:"model"`
						Tools []json.RawMessage `json:"tools"`
					} `json:"responses"`
				} `json:"delegation"`
			} `json:"session"`
			Transport struct {
				Type string `json:"type"`
				SDP  string `json:"sdp"`
			} `json:"transport"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Errorf("upstream expected JSON: %v", err)
		}
		if payload.Transport.Type != "webrtc" || payload.Transport.SDP != offer {
			t.Errorf("invalid WebRTC transport: %+v", payload.Transport)
		}
		cfg := payload.Session
		if cfg.Model != "gpt-live-1.2" || cfg.Instructions == "" || cfg.Audio.Output.Voice != "marin" ||
			cfg.Audio.Format != nil || cfg.Store == nil || *cfg.Store {
			t.Error("invalid Live startup configuration")
		}
		if cfg.Delegation.Type != "responses" || cfg.Delegation.Responses.Model != "gpt-6.3-astra" ||
			len(cfg.Delegation.Responses.Tools) == 0 {
			t.Error("missing backend model or tools")
		}
		ch := cfg.Client.DataChannel
		if ch.AllowedClientEvents == nil || len(ch.AllowedClientEvents) != 0 ||
			ch.AllowedServerEvents == nil || len(ch.AllowedServerEvents) != 0 {
			t.Error("browser data channel must deny all control and provider events")
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"session":{"id":"live_test123"},"transport":{"type":"webrtc","sdp":"v=0\r\no=answer-sdp\r\n"}}`)
	}))
	defer up.Close()

	var launched string
	g := newTestGateway(t, up.URL, 0, &launched)
	req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader(offer))
	req.Header.Set("Content-Type", "application/sdp")
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK || w.Body.String() != answer {
		t.Fatalf("status = %d, body = %q", w.Code, w.Body.String())
	}
	if w.Header().Get("Content-Type") != "application/sdp" || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("unexpected answer headers: %v", w.Header())
	}
	if launched != "live_test123" {
		t.Fatalf("desk launched with session ID %q", launched)
	}
}

func TestOfferUsesConfiguredProviderBase(t *testing.T) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatal(err)
	}
	token := "dummy_" + hex.EncodeToString(raw[:])
	provider := httptest.NewServer(dummyopenai.New(token).Handler())
	defer provider.Close()
	var launched string
	g := newTestGateway(t, "", 0, &launched)
	g.Cfg.OpenAIKey = token
	g.Cfg.OpenAIBaseURL = provider.URL

	req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\r\ns=random-"+hex.EncodeToString(raw[8:])+"\r\n"))
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", w.Code, w.Body.String())
	}
	if !strings.HasPrefix(launched, "live_dummy_") {
		t.Fatalf("configured provider call ID = %q", launched)
	}
}

func TestOfferBudgetBreaker(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called when budget is tripped")
	}))
	defer up.Close()

	var launched string
	g := newTestGateway(t, up.URL, 30 /* >= 25 budget */, &launched)

	req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\noffer"))
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, req)

	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("status = %d, want 429", w.Code)
	}
	if launched != "" {
		t.Fatal("desk must not launch past budget")
	}
}

func TestOfferRejectsEmptyBody(t *testing.T) {
	var launched string
	g := newTestGateway(t, "http://127.0.0.1:1", 0, &launched)
	req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("   "))
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestOfferRejectsUntrustedOrigin(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("upstream must not be called for an untrusted origin")
	}))
	defer up.Close()

	var launched string
	g := newTestGateway(t, up.URL, 0, &launched)
	req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\noffer"))
	req.Header.Set("Origin", "https://untrusted.example")
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", w.Code)
	}
}

func TestOfferRejectsInvalidUpstreamSession(t *testing.T) {
	const valid = `{"session":{"id":"live_A-b_0"},"transport":{"type":"webrtc","sdp":"v=0\r\ns=answer\r\n"}}`
	tests := map[string]string{
		"missing session": "{}",
		"realtime call":   strings.Replace(valid, "live_A-b_0", "rtc_A-b_0", 1),
		"empty ID":        strings.Replace(valid, "live_A-b_0", "live_", 1),
		"unsafe ID":       strings.Replace(valid, "live_A-b_0", "live_a/../b", 1),
		"excessive ID":    strings.Replace(valid, "live_A-b_0", "live_"+strings.Repeat("x", 129), 1),
		"wrong transport": strings.Replace(valid, "webrtc", "sip", 1),
		"invalid answer":  strings.Replace(valid, "v=0", "not SDP", 1),
		"trailing JSON":   valid + "{}",
		"oversized":       valid + strings.Repeat(" ", maxSignalingBytes),
	}
	for name, payload := range tests {
		t.Run(name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusCreated)
				_, _ = io.WriteString(w, payload)
			}))
			defer up.Close()
			var launched string
			g := newTestGateway(t, up.URL, 0, &launched)
			req := httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\noffer"))
			w := httptest.NewRecorder()
			g.Routes().ServeHTTP(w, req)
			if w.Code != http.StatusBadGateway || launched != "" {
				t.Fatalf("status = %d, launched = %q", w.Code, launched)
			}
		})
	}
}

func TestOfferRejectsMalformedOrOversizedSDPBeforeProvider(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("bad SDP must not create a billable session")
	}))
	defer up.Close()
	var launched string
	g := newTestGateway(t, up.URL, 0, &launched)
	for _, tc := range []struct {
		offer string
		want  int
	}{
		{"not SDP", http.StatusBadRequest},
		{"v=0\r\n", http.StatusBadRequest},
		{"v=0\r\ns=invalid\x00", http.StatusBadRequest},
		{"v=0\r\ns=invalid\xff", http.StatusBadRequest},
		{"v=0\ns=" + strings.Repeat("x", maxSignalingBytes), http.StatusRequestEntityTooLarge},
	} {
		w := httptest.NewRecorder()
		g.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader(tc.offer)))
		if w.Code != tc.want {
			t.Errorf("status = %d, want %d", w.Code, tc.want)
		}
	}
}

func TestOfferNeverRedirectsOrPublishesUpstreamErrors(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/live/sessions" {
			t.Error("redirect followed")
		}
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusTemporaryRedirect)
		_, _ = io.WriteString(w, "untrusted diagnostic data")
	}))
	defer up.Close()
	var launched string
	g := newTestGateway(t, up.URL, 0, &launched)
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\noffer")))
	if w.Code != http.StatusBadGateway || launched != "" || strings.Contains(w.Body.String(), "untrusted") {
		t.Fatalf("unexpected relay: %d %q launched=%q", w.Code, w.Body.String(), launched)
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	select {
	case e := <-g.Bus.Subscribe(ctx, true):
		if e.Kind != events.KindErrorVoice || strings.Contains(string(e.Payload), "untrusted") {
			t.Fatalf("unexpected event: %+v", e)
		}
	case <-ctx.Done():
		t.Fatal("no voice failure event")
	}
}
