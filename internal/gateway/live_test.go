package gateway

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
	"github.com/coder/websocket/wsjson"
	"github.com/oklog/ulid/v2"

	"thornhill/internal/desk"
	"thornhill/internal/dummyopenai"
	"thornhill/internal/events"
	"thornhill/internal/store"
)

func controlSocket(t *testing.T, g *Gateway) *websocket.Conn {
	t.Helper()
	server := httptest.NewServer(g.Routes())
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.CloseNow() })
	return c
}

func readControlEvent(t *testing.T, c *websocket.Conn, wantKind string) events.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var msg struct {
		Type  string       `json:"type"`
		Event events.Event `json:"event"`
	}
	if err := wsjson.Read(ctx, c, &msg); err != nil {
		t.Fatal(err)
	}
	if msg.Type != "event" || msg.Event.Kind != wantKind {
		t.Fatalf("want %s, got %+v", wantKind, msg)
	}
	return msg.Event
}

func TestControlLinkRejectsDifferentSchemeOnSameHost(t *testing.T) {
	g := newTestGateway(t, "", 0, nil)
	req := httptest.NewRequest(http.MethodGet, "https://desk.example/ws", nil)
	req.Header.Set("Origin", "http://desk.example")
	rec := httptest.NewRecorder()
	g.Routes().ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin WS status = %d, want 403", rec.Code)
	}
}

func TestReconnectRecoversOnlyCurrentSessionAndBriefing(t *testing.T) {
	g := newTestGateway(t, "", 0, nil)
	d := &desk.Desk{}
	g.current = d
	g.publishDeskState(d, desk.StateLive, "")
	g.publishBriefing(d, events.KindBriefingPending, map[string]any{"id": "current", "lines": []string{"result"}})
	// Retained state must survive the entire 256-event ring rolling over.
	for i := 0; i < 300; i++ {
		g.Bus.Publish(events.KindUsage, "", nil)
	}
	g.publishBriefing(&desk.Desk{}, events.KindBriefingPending, map[string]any{"id": "stale"})
	c := controlSocket(t, g)
	readControlEvent(t, c, events.KindSessionState)
	e := readControlEvent(t, c, events.KindBriefingPending)
	if !strings.Contains(string(e.Payload), "current") {
		t.Fatalf("wrong briefing: %s", e.Payload)
	}

	g.publishBriefing(d, events.KindBriefingPending, map[string]any{"id": "new", "lines": []string{"result"}})
	g.publishBriefing(d, events.KindBriefingAcknowledged, map[string]string{"id": "new"})
	c = controlSocket(t, g)
	readControlEvent(t, c, events.KindSessionState)
	readControlEvent(t, c, events.KindBriefingAcknowledged)

	g.publishDeskState(d, desk.StateParked, "explicit")
	g.publishBriefing(d, events.KindBriefingPending, map[string]any{"id": "late"})
	marker := g.Bus.Publish(events.KindUsage, "", nil)
	c = controlSocket(t, g)
	readControlEvent(t, c, events.KindSessionState)
	// Drain all replayed events through the marker. In particular no stale
	// pending or acknowledged briefing can follow the parked snapshot.
	for {
		if readControlEvent(t, c, events.KindUsage).Seq == marker.Seq {
			break
		}
	}
}

func TestFailedSidebandParksTheBrowser(t *testing.T) {
	up := httptest.NewServer(http.NotFoundHandler())
	defer up.Close()
	g := newTestGateway(t, "", 0, nil)
	g.Cfg.OpenAILiveWSURL = "ws" + strings.TrimPrefix(up.URL, "http") + "/v1/live/sessions"
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	evs := g.Bus.Subscribe(ctx, false)
	g.Dispatcher = emptyDispatcher{}
	g.startDesk("live_attach_failure")
	for {
		select {
		case e := <-evs:
			if e.Kind == events.KindSessionState {
				if !strings.Contains(string(e.Payload), "PARKED") {
					t.Fatalf("unexpected state on attach failure: %s", e.Payload)
				}
				if err := g.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				return
			}
		case <-ctx.Done():
			t.Fatal("no park event after sideband failure")
		}
	}
}

type emptyDispatcher struct{ desk.Dispatcher }

func (emptyDispatcher) Active(context.Context) ([]store.Job, error) { return nil, nil }

type briefingStore struct {
	fakeStore
	claimed      atomic.Bool
	acknowledged chan int64
}

func (s *briefingStore) ClaimPendingAttention(context.Context, string, int, time.Duration) ([]store.Attention, error) {
	if s.claimed.Swap(true) {
		return nil, nil
	}
	return []store.Attention{{ID: 42, SpeechText: "Job complete."}}, nil
}
func (*briefingStore) ReleaseAttentionClaim(context.Context, string) error { return nil }
func (s *briefingStore) MarkAttentionSpoken(_ context.Context, _ string, ids []int64) (int64, error) {
	for _, id := range ids {
		s.acknowledged <- id
	}
	return int64(len(ids)), nil
}

func TestLiveBriefingRequiresExplicitControlReceipt(t *testing.T) {
	up := httptest.NewServer(dummyopenai.New("sk-test").Handler())
	defer up.Close()
	g := newTestGateway(t, up.URL, 0, nil)
	g.Cfg.OpenAILiveWSURL = "ws" + strings.TrimPrefix(up.URL, "http") + "/v1/live/sessions"
	g.Cfg.QuietAfter, g.Cfg.ParkAfter, g.Cfg.RolloverAt = time.Minute, time.Hour, time.Hour
	st := &briefingStore{acknowledged: make(chan int64, 2)}
	g.Store = st
	g.Dispatcher = emptyDispatcher{}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	defer func() {
		if err := g.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	w := httptest.NewRecorder()
	g.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\r\ns=test\r\n")))
	if w.Code != http.StatusOK {
		t.Fatalf("offer = %d %q", w.Code, w.Body.String())
	}
	deskID := w.Header().Get("X-Thornhill-Desk-ID")
	if _, err := ulid.ParseStrict(deskID); err != nil {
		t.Fatalf("missing local desk ID: %q", deskID)
	}
	c := controlSocket(t, g)
	state := readControlEvent(t, c, events.KindSessionState)
	var session struct {
		DeskID string `json:"desk_id"`
	}
	if json.Unmarshal(state.Payload, &session) != nil || session.DeskID != deskID ||
		strings.Contains(string(state.Payload), "live_dummy_") {
		t.Fatalf("state did not match the /offer generation: %s", state.Payload)
	}
	e := readControlEvent(t, c, events.KindBriefingPending)
	var briefing struct {
		ID string `json:"id"`
	}
	if json.Unmarshal(e.Payload, &briefing) != nil || briefing.ID == "" {
		t.Fatalf("invalid briefing payload %q", e.Payload)
	}
	// A stale or untagged browser must not park or acknowledge the
	// active desk's briefing. Use a valid text turn as a
	// barrier to prove the new desk still answers the current browser.
	oldID := store.NewULID()
	for _, msg := range []map[string]string{
		{"type": "park"},
		{"type": "park", "desk_id": oldID},
		{"type": "briefing_ack", "desk_id": oldID, "id": briefing.ID},
		{"type": "briefing_ack", "desk_id": deskID, "id": "stale-batch"},
		{"type": "text", "desk_id": deskID, "text": "Check the board."},
	} {
		if err := wsjson.Write(ctx, c, msg); err != nil {
			t.Fatal(err)
		}
	}
	readControlEvent(t, c, events.KindUsage)
	readControlEvent(t, c, events.KindTranscriptOut)
	select {
	case id := <-st.acknowledged:
		t.Fatalf("delivery marked without a matching browser receipt: %d", id)
	default:
	}
	if err := wsjson.Write(ctx, c, map[string]string{"type": "briefing_ack", "desk_id": deskID, "id": briefing.ID}); err != nil {
		t.Fatal(err)
	}
	readControlEvent(t, c, events.KindBriefingAcknowledged)
	select {
	case id := <-st.acknowledged:
		if id != 42 {
			t.Errorf("wrong acknowledged attention %d", id)
		}
	case <-ctx.Done():
		t.Error("observer never acknowledged")
	}

	// A second /offer replaces the desk without closing the browser's
	// control socket. Only the new generation can still issue commands.
	w = httptest.NewRecorder()
	g.Routes().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/offer", strings.NewReader("v=0\r\ns=replace\r\n")))
	newID := w.Header().Get("X-Thornhill-Desk-ID")
	if w.Code != http.StatusOK || newID == "" || newID == deskID {
		t.Fatalf("handoff did not issue a fresh desk ID: %d %q", w.Code, newID)
	}
	state = readControlEvent(t, c, events.KindSessionState)
	if !strings.Contains(string(state.Payload), newID) || !strings.Contains(string(state.Payload), "LIVE") {
		t.Fatalf("wrong replacement state: %s", state.Payload)
	}
	for _, m := range []map[string]string{
		{"type": "text", "desk_id": deskID, "text": "Message from a previous tab."},
		{"type": "park", "desk_id": newID},
	} {
		if err := wsjson.Write(ctx, c, m); err != nil {
			t.Fatal(err)
		}
	}
	for _, want := range []string{"PARKING", "PARKED"} {
		e := readControlEvent(t, c, events.KindSessionState)
		if !strings.Contains(string(e.Payload), newID) || !strings.Contains(string(e.Payload), want) {
			t.Fatalf("wrong replacement state: %s", e.Payload)
		}
	}
}
