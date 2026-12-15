// Package dummyopenai implements a deterministic, non-AI subset of the
// OpenAI Live, Realtime speech, and HTTP contracts used by Thornhill. It is a
// disposable conformance provider for tests; it never executes model output.
package dummyopenai

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

type Provider struct {
	Token    string
	mu       sync.Mutex
	sessions map[string]string // Live session ID to model
}

func New(token string) *Provider {
	return &Provider{Token: token, sessions: make(map[string]string)}
}

func (p *Provider) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", p.health)
	mux.HandleFunc("POST /v1/live/sessions", p.createSession)
	mux.HandleFunc("GET /v1/live/sessions/{id}/attach", p.sideband)
	mux.HandleFunc("GET /v1/realtime", p.realtimeSpeech)
	mux.HandleFunc("POST /v1/audio/speech", p.speech)
	mux.HandleFunc("POST /v1/chat/completions", p.chat)
	return p.auth(mux)
}

func (p *Provider) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/health" && p.Token != "" && r.Header.Get("Authorization") != "Bearer "+p.Token {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (p *Provider) health(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"status":"ok","provider":"dummy-openai"}`)
}

func (p *Provider) createSession(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Session struct {
			Model      string `json:"model"`
			Delegation struct {
				Type      string `json:"type"`
				Responses struct {
					Model string `json:"model"`
				} `json:"responses"`
			} `json:"delegation"`
		} `json:"session"`
		Transport struct {
			Type string `json:"type"`
			SDP  string `json:"sdp"`
		} `json:"transport"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil ||
		req.Session.Model == "" || req.Session.Delegation.Type != "responses" || req.Session.Delegation.Responses.Model == "" ||
		req.Transport.Type != "webrtc" || !strings.HasPrefix(req.Transport.SDP, "v=0") {
		http.Error(w, "expected Live WebRTC offer with Responses delegation", http.StatusBadRequest)
		return
	}
	id := "live_dummy_" + rand.Text()
	p.mu.Lock()
	p.sessions[id] = req.Session.Model
	p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusCreated)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"session":   map[string]string{"id": id},
		"transport": map[string]string{"type": "webrtc", "sdp": "v=0\r\ns=dummy-openai\r\n"},
	})
}

func (p *Provider) sideband(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	p.mu.Lock()
	model, ok := p.sessions[id]
	p.mu.Unlock()
	if !ok {
		http.Error(w, "unknown Live session", http.StatusNotFound)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close(websocket.StatusNormalClosure, "done")
	ctx := r.Context()
	// Attaching does not create a session or produce a readiness event.
	var pendingInput bool
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var cmd struct {
			Type         string          `json:"type"`
			EventID      string          `json:"event_id"`
			Content      string          `json:"content"`
			DelegationID json.RawMessage `json:"delegation_id"`
			Item         struct {
				Type    string `json:"type"`
				Role    string `json:"role"`
				Content []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"item"`
		}
		reject := func(code, message string) error {
			return writeJSON(ctx, conn, map[string]any{
				"type": "error", "event_id": "evt_" + rand.Text(),
				"error": map[string]string{
					"type": "invalid_request_error", "code": code, "message": message, "client_event_id": cmd.EventID,
				},
			})
		}
		if json.Unmarshal(raw, &cmd) != nil {
			if reject("invalid_json", "invalid command") != nil {
				return
			}
			continue
		}
		switch cmd.Type {
		case "session.commentary.append", "session.thinking.append":
			if string(cmd.DelegationID) != "null" || strings.TrimSpace(cmd.Content) == "" {
				err = reject("invalid_context", "expected content and a null delegation_id")
				break
			}
			err = writeJSON(ctx, conn, map[string]any{
				"type": cmd.Type + "ed", "event_id": "evt_" + rand.Text(), "client_event_id": cmd.EventID,
				"start_ms": 0, "end_ms": 0,
			})
		case "response.item.create":
			parts := cmd.Item.Content
			if cmd.Item.Type != "message" || cmd.Item.Role != "user" ||
				len(parts) != 1 || parts[0].Type != "input_text" || strings.TrimSpace(parts[0].Text) == "" {
				err = reject("invalid_item", "expected a typed user message")
				break
			}
			// Queuing an item alone must not start a response.
			pendingInput = true
		case "response.create":
			if !pendingInput {
				err = reject("missing_item", "expected typed input before response.create")
				break
			}
			pendingInput = false
			err = sendResponse(ctx, conn, cmd.EventID)
		case "session.close":
			p.mu.Lock()
			delete(p.sessions, id)
			p.mu.Unlock()
			_ = writeJSON(ctx, conn, map[string]any{
				"type": "session.closed", "event_id": "evt_" + rand.Text(), "client_event_id": cmd.EventID,
				"reason": "close_requested", "session": map[string]string{"id": id, "model": model},
				"usage": map[string]int{"seconds": 1, "active_seconds": 1, "paused_seconds": 0},
			})
			return
		default:
			err = reject("unsupported_event", "unsupported event type")
		}
		if err != nil {
			return
		}
	}
}

func sendResponse(ctx context.Context, conn *websocket.Conn, clientEventID string) error {
	delegationID := "del_" + rand.Text()
	responseID := "resp_dummy_" + rand.Text()
	// Live forwards lifecycle snapshots with an empty output array. Speech
	// transcripts arrive separately and have no corresponding "done" event.
	lifecycle := func(kind, status string, seq int) map[string]any {
		response := map[string]any{
			"id": responseID, "status": status, "output": []any{}, "tools": []any{}, "instructions": nil,
		}
		if status == "completed" {
			response["usage"] = map[string]int{"input_tokens": 1, "output_tokens": 1, "total_tokens": 2}
		}
		return map[string]any{
			"type": "response.event", "delegation_id": delegationID,
			"event": map[string]any{"type": kind, "sequence_number": seq, "response": response},
		}
	}
	for _, event := range []map[string]any{
		{
			"type": "session.delegation.created", "offset_ms": 0,
			"delegation": map[string]string{
				"type": "delegation", "id": delegationID, "target": "responses", "response_id": responseID,
			},
		},
		lifecycle("response.created", "in_progress", 0),
		lifecycle("response.completed", "completed", 1),
		{"type": "session.output_transcript.delta", "delta": "deterministic dummy response", "start_ms": 0, "end_ms": 1000},
	} {
		event["event_id"] = "evt_" + rand.Text()
		if clientEventID != "" {
			event["client_event_id"] = clientEventID
		}
		if err := writeJSON(ctx, conn, event); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) realtimeSpeech(w http.ResponseWriter, r *http.Request) {
	if r.URL.Query().Get("model") == "" || r.URL.Query().Has("call_id") {
		http.Error(w, "expected speech model", http.StatusBadRequest)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx := r.Context()
	if writeJSON(ctx, conn, map[string]any{"type": "session.created"}) != nil {
		return
	}
	read := func() map[string]any {
		_, raw, readErr := conn.Read(ctx)
		if readErr != nil {
			return nil
		}
		var event map[string]any
		if json.Unmarshal(raw, &event) != nil {
			return nil
		}
		return event
	}
	update := read()
	session, _ := update["session"].(map[string]any)
	audio, _ := session["audio"].(map[string]any)
	output, _ := audio["output"].(map[string]any)
	format, _ := output["format"].(map[string]any)
	modalities, _ := session["output_modalities"].([]any)
	voice, _ := output["voice"].(string)
	if update["type"] != "session.update" || session["type"] != "realtime" || len(modalities) != 1 || modalities[0] != "audio" || voice == "" || format["type"] != "audio/pcm" || format["rate"] != float64(24000) {
		_ = writeJSON(ctx, conn, map[string]any{"type": "error"})
		return
	}
	if writeJSON(ctx, conn, map[string]any{"type": "session.updated"}) != nil {
		return
	}
	itemEvent := read()
	item, _ := itemEvent["item"].(map[string]any)
	content, _ := item["content"].([]any)
	if itemEvent["type"] != "conversation.item.create" || item["role"] != "user" || len(content) != 1 {
		return
	}
	part, _ := content[0].(map[string]any)
	text, _ := part["text"].(string)
	if part["type"] != "input_text" || text == "" {
		return
	}
	if read()["type"] != "response.create" {
		return
	}
	for _, event := range []map[string]any{
		{"type": "response.created", "response": map[string]any{"id": "resp_dummy"}},
		{"type": "response.output_audio.delta", "response_id": "resp_dummy", "delta": "AAA="},
		{"type": "response.output_audio.delta", "response_id": "resp_dummy", "delta": "AAA="},
		{"type": "response.output_audio.done", "response_id": "resp_dummy"},
		{"type": "response.output_audio_transcript.done", "response_id": "resp_dummy", "transcript": text},
		{"type": "response.done", "response": map[string]any{"id": "resp_dummy", "status": "completed"}},
	} {
		if writeJSON(ctx, conn, event) != nil {
			return
		}
	}
}

func writeJSON(ctx context.Context, conn *websocket.Conn, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	writeCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	return conn.Write(writeCtx, websocket.MessageText, data)
}

func (p *Provider) speech(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Input string `json:"input"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || request.Input == "" {
		http.Error(w, "invalid speech request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "audio/mpeg")
	// Minimal deterministic marker, not synthesized audio.
	_, _ = w.Write([]byte("ID3\x04\x00\x00\x00\x00\x00\x00DUMMY"))
}

func (p *Provider) chat(w http.ResponseWriter, r *http.Request) {
	var request struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&request); err != nil || len(request.Messages) == 0 {
		http.Error(w, "invalid chat request", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"id":      "chatcmpl_dummy",
		"choices": []map[string]any{{"message": map[string]string{"role": "assistant", "content": "deterministic dummy summary"}}},
		"usage":   map[string]int{"prompt_tokens": 1, "completion_tokens": 1},
	})
}

type Endpoint struct {
	BaseURL       string `json:"base_url"`
	LiveWSURL     string `json:"live_ws_url"`
	RealtimeWSURL string `json:"realtime_ws_url"`
}

func ParseEndpoint(line string) (Endpoint, error) {
	var ep Endpoint
	if json.Unmarshal([]byte(line), &ep) != nil || ep.BaseURL == "" || ep.LiveWSURL == "" || ep.RealtimeWSURL == "" {
		return Endpoint{}, errors.New("invalid dummy provider endpoint line")
	}
	return ep, nil
}

func EndpointJSON(baseURL string) ([]byte, error) {
	if !strings.HasPrefix(baseURL, "http://") && !strings.HasPrefix(baseURL, "https://") {
		return nil, fmt.Errorf("unsupported base URL %q", baseURL)
	}
	wsURL := "ws" + strings.TrimPrefix(baseURL, "http")
	return json.Marshal(Endpoint{
		BaseURL:       baseURL,
		LiveWSURL:     wsURL + "/v1/live/sessions",
		RealtimeWSURL: wsURL + "/v1/realtime",
	})
}
