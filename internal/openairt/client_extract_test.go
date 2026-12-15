package openairt

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
)

func TestDialURLRejectsUnsafeEndpointsBeforeNetwork(t *testing.T) {
	t.Parallel()
	// A cancelled context ensures that a regression cannot make a real call.
	// An attach failure would indicate we incorrectly reached the dialer.
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for _, endpoint := range []string{
		"http://models.example.test/v1/live/sessions",
		"ws://models.example.test/v1/live/sessions",
		"ws://192.0.2.1/v1/live/sessions",
		"wss://user:pass@models.example.test/v1/live/sessions",
		"wss://models.example.test/v1/live/sessions#fragment",
		"wss://models.example.test/v1/live/sessions?model=unexpected",
		"wss:///v1/live/sessions",
		"not-a-url",
	} {
		_, err := DialURL(ctx, "secret", "live_valid", endpoint, "")
		if err == nil || (!strings.Contains(err.Error(), "endpoint") && !strings.Contains(err.Error(), "requires wss")) {
			t.Errorf("endpoint %q was not rejected before dialing: %v", endpoint, err)
		}
	}
	for _, id := range []string{"", "live_", "rtc_old", "live_../other", "live_x%2fy", "live_x?key", "live_" + strings.Repeat("x", 129)} {
		_, err := DialURL(ctx, "secret", id, "", "")
		if err == nil || !strings.Contains(err.Error(), "session ID") {
			t.Errorf("session ID %q was not rejected before dialing: %v", id, err)
		}
	}
}

func TestLiveSidebandAttachAndFilterAudio(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.RequestURI() != "/v1/live/sessions/live_test-01/attach" ||
			r.Header.Get("Authorization") != "Bearer dummy-token" || r.Header.Get("OpenAI-Safety-Identifier") != "test-operator" {
			t.Error("wrong attach path, method, or credentials")
			http.Error(w, "bad attach", http.StatusBadRequest)
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		// Sideband has no ready handshake. Reflected audio must never reach
		// the Desk even when it precedes the first transcript event.
		for _, raw := range []string{
			`{"type":"session.input_audio.append","audio":"AQI="}`,
			`{"type":"session.output_audio.delta","delta":"AwQ="}`,
			`{"type":"session.input_transcript.delta","event_id":"evt_in","delta":"hello"}`,
			`{"type":"session.output_transcript.delta","event_id":"evt_out","delta":"hi"}`,
		} {
			if err := conn.Write(ctx, websocket.MessageText, []byte(raw)); err != nil {
				t.Error(err)
				return
			}
		}
		kind, data, err := conn.Read(ctx)
		var cmd struct{ Type string }
		if err != nil || kind != websocket.MessageText || json.Unmarshal(data, &cmd) != nil || cmd.Type != "session.close" {
			t.Errorf("expected session.close: %q err=%v", data, err)
			return
		}
		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"session.closed","reason":"close_requested","usage":{"seconds":2.5}}`)); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()

	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/live/sessions/"
	client, err := DialURL(ctx, "dummy-token", "live_test-01", endpoint, "test-operator")
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	for _, want := range []struct{ kind, id, text string }{
		{"session.input_transcript.delta", "evt_in", "hello"},
		{"session.output_transcript.delta", "evt_out", "hi"},
	} {
		ev, err := client.Read(ctx)
		if err != nil || ev.Type != want.kind || ev.ID != want.id || ev.Delta != want.text {
			t.Fatalf("want %+v, got %+v err=%v", want, ev, err)
		}
	}
	if err := client.Send(ctx, map[string]string{"type": "session.close"}); err != nil {
		t.Fatal(err)
	}
	ev, err := client.Read(ctx)
	if err != nil || ev.Type != "session.closed" || ev.Reason != "close_requested" || ev.Usage.Seconds != 2.5 {
		t.Fatalf("unexpected session closure: %+v err=%v", ev, err)
	}
}

func TestLiveSidebandRejectsRedirect(t *testing.T) {
	t.Parallel()
	var followed atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			followed.Store(true)
			return
		}
		http.Redirect(w, r, "/other", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/v1/live/sessions"
	if _, err := DialURL(t.Context(), "secret", "live_test", endpoint, ""); err == nil || followed.Load() {
		t.Fatal("sideband must not follow redirects with provider credentials")
	}
}

func TestDecodeDelegatedResponse(t *testing.T) {
	t.Parallel()
	call, err := decode([]byte(`{
		"type":"response.event","event_id":"evt_call","delegation_id":"del_a",
		"event":{"type":"response.output_item.done","item":{
			"type":"function_call","status":"completed","call_id":"call_status","name":"job_status","arguments":"{\"job\":\"audit\"}"
		}}
	}`))
	if err != nil || call.Type != "response.event" || call.ID != "evt_call" || call.DelegationID != "del_a" ||
		call.Event.Type != "response.output_item.done" || call.Event.Item.Type != "function_call" || call.Event.Item.Status != "completed" ||
		call.Event.Item.FuncCall != (FuncCall{CallID: "call_status", Name: "job_status", Arguments: `{"job":"audit"}`}) {
		t.Fatalf("unexpected function item: %+v err=%v", call, err)
	}

	// Lifecycle output is not a source of tool calls, even if a provider
	// includes a function call there instead of the usual empty array.
	done, err := decode([]byte(`{
		"type":"response.event","delegation_id":"del_a",
		"event":{"type":"response.completed","response":{
			"id":"resp_a","status":"completed","usage":{"input_tokens":11,"output_tokens":5},
			"output":[{"type":"function_call","call_id":"stale","name":"cancel_job","arguments":"{}"}]
		}}
	}`))
	response := done.Event.Response
	if err != nil || done.Event.Type != "response.completed" || response.ID != "resp_a" || response.Status != "completed" ||
		response.Usage != (Usage{InputTokens: 11, OutputTokens: 5}) || done.Event.Item.FuncCall != (FuncCall{}) {
		t.Fatalf("unexpected response snapshot: %+v err=%v", done, err)
	}
}

func TestDecodeRejectsMalformedEvents(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		`{}`,
		`{"type":`,
		`{"type":"session.input_transcript.delta","delta":{"input":"private"}}`,
		`{"type":"response.event","event":{"type":"response.output_item.done","item":{"type":"function_call","arguments":{"input":"private"}}}}`,
	} {
		ev, err := decode([]byte(raw))
		if err == nil || strings.Contains(err.Error(), "private") || ev.Raw != nil || ev.Type != "" {
			t.Errorf("malformed event was accepted or exposed: %+v err=%v", ev, err)
		}
	}
}
