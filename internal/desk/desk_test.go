package desk

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"thornhill/internal/events"
	"thornhill/internal/openairt"
	"thornhill/internal/store"
)

func TestToolSchemasAlwaysEncodeRequiredAsArray(t *testing.T) {
	t.Parallel()

	for _, tool := range toolset() {
		var schema struct {
			Required json.RawMessage `json:"required"`
		}
		if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
			t.Fatalf("%s parameters: %v", tool.Name, err)
		}
		var required []string
		if err := json.Unmarshal(schema.Required, &required); err != nil {
			t.Errorf("%s required must be an array: %s", tool.Name, schema.Required)
		}
	}
}

func TestResolveApprovalToolDefaultsToOnceAndOffersSaferAlternative(t *testing.T) {
	t.Parallel()
	var got []string
	for _, tool := range toolset() {
		if tool.Name != "resolve_approval" {
			continue
		}
		var schema struct {
			Properties map[string]struct {
				Enum []string `json:"enum"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(tool.Parameters, &schema); err != nil {
			t.Fatal(err)
		}
		got = schema.Properties["decision"].Enum
	}
	want := []string{"allow_once", "deny_once", "use_safer_alternative", "allow_session", "deny_session", "allow_always", "deny_always"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("decision enum = %v, want %v", got, want)
	}
}

func TestApprovalAnnouncementIsProactiveAndConversational(t *testing.T) {
	t.Parallel()
	job := store.Job{
		DisplayName: "System audit",
		Approvals: []store.Approval{{
			ID: "approval-secret-id", Command: "systemctl restart demo",
			Description: "restart the demo service", RequestedAt: time.Now(),
		}},
	}
	payload, _ := json.Marshal(job)
	inj, ok := announcementFor(events.Event{Kind: events.KindJobNeedsApproval, Payload: payload})
	if !ok || !inj.isQuestion {
		t.Fatalf("announcement flags: %+v, ok=%v", inj, ok)
	}
	for _, want := range []string{"System audit", "job_status", "safer alternative", "only if the operator asks", "Do not resolve"} {
		if !strings.Contains(inj.text, want) {
			t.Errorf("announcement missing %q: %s", want, inj.text)
		}
	}
}

func TestParkedApprovalAnnouncementCannotResolveStaleAuthority(t *testing.T) {
	t.Parallel()
	job := store.Job{DisplayName: "System audit", Status: store.StatusParkedApproval,
		Approvals: []store.Approval{{ID: "stale-id", DecisionNonce: "stale-nonce", State: store.ApprovalStateParked}}}
	payload, _ := json.Marshal(job)
	inj, ok := announcementFor(events.Event{Kind: events.KindJobApprovalParked, Payload: payload})
	if !ok || inj.isQuestion {
		t.Fatalf("announcement flags: %+v, ok=%v", inj, ok)
	}
	for _, want := range []string{"without allowing or denying", "resume_job", "fresh authority request", "Do not call resolve_approval"} {
		if !strings.Contains(inj.text, want) {
			t.Errorf("parked announcement missing %q: %s", want, inj.text)
		}
	}

	view := full(job)
	if _, ok := view["pending_approval"]; ok {
		t.Fatalf("parked request exposed as pending: %#v", view)
	}
	if _, ok := view["approval_choices"]; ok {
		t.Fatalf("parked request exposed authority choices: %#v", view)
	}
	if _, ok := view["parked_approval"]; !ok {
		t.Fatalf("parked evidence missing: %#v", view)
	}
	encoded, _ := json.Marshal(view)
	if strings.Contains(string(encoded), "stale-id") || strings.Contains(string(encoded), "stale-nonce") {
		t.Fatalf("parked authority token leaked through desk view: %s", encoded)
	}
}

type attentionTestStore struct {
	claimed      []store.Attention
	acknowledged []int64
	released     bool
	summary      string
	summarySaved int
}

func (s *attentionTestStore) GetSummary(context.Context, string) (string, time.Time, error) {
	return s.summary, time.Unix(1_700_000_000, 0), nil
}
func (s *attentionTestStore) SaveSummary(context.Context, string, string) error {
	s.summarySaved++
	return nil
}
func (*attentionTestStore) AddUsage(context.Context, string, int64, int64, float64) error {
	return nil
}
func (s *attentionTestStore) ClaimPendingAttention(context.Context, string, int, time.Duration) ([]store.Attention, error) {
	items := s.claimed
	s.claimed = nil
	return items, nil
}
func (s *attentionTestStore) ReleaseAttentionClaim(context.Context, string) error {
	s.released = true
	return nil
}
func (s *attentionTestStore) MarkAttentionSpoken(_ context.Context, _ string, ids []int64) (int64, error) {
	s.acknowledged = append(s.acknowledged, ids...)
	return int64(len(ids)), nil
}

func testDesk(t *testing.T, client liveClient) *Desk {
	t.Helper()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	d := New(Deps{
		Bus:       events.NewBus(nil, log),
		Log:       log,
		FSMConfig: DefaultFSMConfig(time.Minute, time.Hour, time.Hour),
	})
	d.client = client
	d.Store = &attentionTestStore{}
	d.Dispatcher = &emptyDispatcher{}
	d.fsm.CallStarted(time.Now())
	return d
}

type emptyDispatcher struct{ Dispatcher }

func (*emptyDispatcher) Active(context.Context) ([]store.Job, error) { return nil, nil }

type parallelDispatcher struct {
	Dispatcher
	started chan string
	release chan struct{}
}

func (p *parallelDispatcher) Dispatch(ctx context.Context, name, task string) (store.Job, error) {
	select {
	case p.started <- name:
	case <-ctx.Done():
		return store.Job{}, ctx.Err()
	}
	select {
	case <-p.release:
		return store.Job{ID: name, DisplayName: name}, nil
	case <-ctx.Done():
		return store.Job{}, ctx.Err()
	}
}

type recordingLive struct {
	messages []sentMessage
}
type sentMessage struct {
	Type    string `json:"type"`
	Content string `json:"content"`
	Item    struct {
		Type    string `json:"type"`
		Role    string `json:"role"`
		Content []struct {
			Text string `json:"text"`
		} `json:"content"`
		Output string `json:"output"`
		CallID string `json:"call_id"`
	} `json:"item"`
}

func (*recordingLive) Close() {}
func (*recordingLive) Read(ctx context.Context) (openairt.ServerEvent, error) {
	<-ctx.Done()
	return openairt.ServerEvent{}, ctx.Err()
}
func (r *recordingLive) Send(_ context.Context, msg any) error {
	data, _ := json.Marshal(msg)
	var m sentMessage
	if err := json.Unmarshal(data, &m); err != nil {
		return err
	}
	r.messages = append(r.messages, m)
	return nil
}

func feed(t *testing.T, d *Desk, raw string) {
	t.Helper()
	var ev openairt.ServerEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	if err := d.handleServer(t.Context(), ev); err != nil {
		t.Fatal(err)
	}
}

func TestTypedInputAndOverlappingCaptions(t *testing.T) {
	c := &recordingLive{}
	d := testDesk(t, c)
	ctx := t.Context()
	if err := d.request(ctx, "please check A0042"); err != nil {
		t.Fatal(err)
	}
	if len(c.messages) != 2 || c.messages[0].Type != "response.item.create" || c.messages[0].Item.Role != "user" || c.messages[0].Item.Content[0].Text != "please check A0042" || c.messages[1].Type != "response.create" {
		t.Fatalf("typed turn=%+v", c.messages)
	}
	feed(t, d, `{"type":"response.event","event":{"type":"response.created","response":{"id":"r"}}}`)
	feed(t, d, `{"type":"response.event","event":{"type":"response.completed","response":{"id":"r","output":[]}}}`)
	ch := d.Bus.Subscribe(ctx, false)
	feed(t, d, `{"type":"session.input_transcript.delta","event_id":"a","delta":"Hi"}`)
	feed(t, d, `{"type":"session.output_transcript.delta","event_id":"b","delta":"Yes"}`)
	feed(t, d, `{"type":"session.input_transcript.delta","event_id":"a","delta":"Hi"}`)
	feed(t, d, `{"type":"session.input_transcript.delta","event_id":"c","delta":" there"}`)
	feed(t, d, `{"type":"session.output_transcript.delta","event_id":"d","delta":"?"}`)
	if !d.fsm.Busy() {
		t.Fatal("overlapping speech ignored")
	}
	d.flushTranscripts(time.Now().Add(time.Second), false)
	for _, want := range []struct{ kind, text string }{{events.KindTranscriptIn, "Hi there"}, {events.KindTranscriptOut, "Yes?"}} {
		select {
		case ev := <-ch:
			if ev.Kind != want.kind || !strings.Contains(string(ev.Payload), want.text) {
				t.Fatalf("unexpected caption %+v", ev)
			}
		case <-time.After(time.Second):
			t.Fatal("caption never flushed")
		}
	}
	if d.fsm.Busy() || len(c.messages) != 2 {
		t.Fatal("speech triggered a redundant response or failed to drain")
	}
}

func TestToolBatchWaitsForCompletionAndContinuesOnce(t *testing.T) {
	c := &recordingLive{}
	d := testDesk(t, c)
	p := &parallelDispatcher{started: make(chan string, 4), release: make(chan struct{})}
	d.Dispatcher = p
	feed(t, d, `{"type":"response.event","delegation_id":"a","event":{"type":"response.created","response":{"id":"r"}}}`)
	for _, name := range []string{"one", "two", "one"} {
		feed(t, d, fmt.Sprintf(`{"type":"response.event","delegation_id":"a","event":{"type":"response.output_item.done","item":{"type":"function_call","name":"dispatch_job","call_id":"c-%s","arguments":"{\"name\":\"%s\",\"task\":\"do it\"}"}}}`, name, name))
	}
	feed(t, d, `{"type":"response.event","delegation_id":"a","event":{"type":"response.completed","response":{"id":"other"}}}`)
	if d.toolsRunning != 0 {
		t.Fatal("started tools before the matching completion")
	}
	for range 2 {
		feed(t, d, `{"type":"response.event","delegation_id":"a","event":{"type":"response.completed","response":{"id":"r","output":[]}}}`)
	}
	for range 2 {
		select {
		case <-p.started:
		case <-time.After(time.Second):
			t.Fatal("tools did not start concurrently")
		}
	}
	// The sideband keeps reading while tool I/O is outstanding.
	feed(t, d, `{"type":"session.input_transcript.delta","delta":"hello"}`)
	close(p.release)
	if err := d.finishToolBatch(t.Context(), <-d.toolResults); err != nil {
		t.Fatal(err)
	}
	if len(c.messages) != 2 || !d.continuation || d.fsm.CanStartResponse() {
		t.Fatalf("invalid batch handling: %+v", c.messages)
	}
	for i, id := range []string{"c-one", "c-two"} {
		m := c.messages[i]
		var out functionOutputEnvelope
		if m.Type != "response.item.create" || m.Item.Type != "function_call_output" || m.Item.CallID != id || json.Unmarshal([]byte(m.Item.Output), &out) != nil || out.CallID != id || out.Tool != "dispatch_job" {
			t.Fatalf("bad output %+v", m)
		}
	}
	d.flushTranscripts(time.Now(), true)
	if err := d.request(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	if len(c.messages) != 3 || c.messages[2].Type != "response.create" || d.continuation || len(p.started) != 0 {
		t.Fatal("duplicate calls or wrong continuation")
	}
}

func TestIncompleteAndFailedCallsCannotAct(t *testing.T) {
	d := testDesk(t, &recordingLive{})
	feed(t, d, `{"type":"response.event","delegation_id":"d","event":{"type":"response.created","response":{"id":"r"}}}`)
	feed(t, d, `{"type":"response.event","delegation_id":"d","event":{"type":"response.function_call_arguments.done","arguments":"{}"}}`)
	feed(t, d, `{"type":"response.event","delegation_id":"d","event":{"type":"response.output_item.done","item":{"type":"function_call","name":"park_session","call_id":"c","arguments":"{}"}}}`)
	feed(t, d, `{"type":"response.event","delegation_id":"d","event":{"type":"response.failed","response":{"id":"r"}}}`)
	feed(t, d, `{"type":"response.event","delegation_id":"d","event":{"type":"response.completed","response":{"id":"r"}}}`)
	if d.toolsRunning != 0 || !d.fsm.CanStartResponse() {
		t.Fatal("failed work triggered an action or left desk busy")
	}
	var ev openairt.ServerEvent
	ev.Type = "response.event"
	ev.Event.Type = "response.output_item.done"
	ev.Event.Item.Type = "function_call"
	ev.Event.Item.Status = "incomplete"
	if err := d.handleServer(t.Context(), ev); err == nil {
		t.Fatal("accepted incomplete item")
	}
}

func TestParkPreventsFurtherResponses(t *testing.T) {
	c := &recordingLive{}
	d := testDesk(t, c)
	d.RequestPark()
	if err := d.request(t.Context(), "another task"); err != nil {
		t.Fatal(err)
	}
	if len(c.messages) != 0 || d.fsm.State() != StateParking {
		t.Fatal("new work admitted while parking")
	}
}

func TestBriefingRequiresCurrentExplicitReceipt(t *testing.T) {
	c := &recordingLive{}
	d := testDesk(t, c)
	st := &attentionTestStore{claimed: []store.Attention{{ID: 7, SpeechText: "First job done"}, {ID: 3, SpeechText: "Second job done"}}, summary: "a durable completion"}
	d.Store = st
	ctx := t.Context()
	if err := d.welcome(ctx); err != nil {
		t.Fatal(err)
	}
	if len(c.messages) != 2 || !strings.Contains(c.messages[0].Content, st.summary) || st.summarySaved != 0 {
		t.Fatal("debrief context missing or overwritten")
	}
	id := d.briefingID
	if id == "" {
		t.Fatal("briefing ID empty")
	}
	feed(t, d, `{"type":"session.commentary.appended"}`)
	feed(t, d, `{"type":"session.output_transcript.delta","delta":"your jobs are done"}`)
	d.flushTranscripts(time.Now(), true)
	if err := d.markRead(ctx, "old-session"); err != nil {
		t.Fatal(err)
	}
	if len(st.acknowledged) > 0 {
		t.Fatal("implicit or stale acknowledgment")
	}
	st.claimed = []store.Attention{{ID: 9, SpeechText: "Another job done"}}
	for range 2 {
		if err := d.markRead(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	if !reflect.DeepEqual(st.acknowledged, []int64{3, 7}) || d.briefingID == id || d.briefingID == "" {
		t.Fatal("did not advance exactly once")
	}
	d.releaseAttentionClaim()
	if !st.released || len(st.acknowledged) != 2 {
		t.Fatal("unread notices lost at park")
	}
}

func TestContextBoundsPreserveCharacters(t *testing.T) {
	c := &recordingLive{}
	d := testDesk(t, c)
	if err := d.contextUpdate(t.Context(), "session.thinking.append", strings.Repeat("💡", 600)); err != nil {
		t.Fatal(err)
	}
	if got := c.messages[0].Content; len(got) > 480 || strings.Contains(got, "�") {
		t.Errorf("bad UTF-8 boundary: %q", got)
	}
}

type usageStore struct {
	attentionTestStore
	cost   float64
	tokens int64
}

func (s *usageStore) AddUsage(_ context.Context, _ string, in, out int64, cost float64) error {
	s.cost += cost
	s.tokens += in + out
	return nil
}

func TestLiveUsageAndResponseReplay(t *testing.T) {
	d := testDesk(t, &recordingLive{})
	st := &usageStore{}
	d.Store = st
	for _, n := range []int{30, 30, 1, 60} {
		feed(t, d, fmt.Sprintf(`{"type":"session.usage.updated","usage":{"seconds":%d}}`, n))
	}
	for range 2 {
		feed(t, d, `{"type":"response.event","event":{"type":"response.created","response":{"id":"r"}}}`)
		feed(t, d, `{"type":"response.event","event":{"type":"response.completed","response":{"id":"r","usage":{"input_tokens":11,"output_tokens":5}}}}`)
	}
	if st.cost != 0.05 || st.tokens != 16 || d.fsm.Busy() {
		t.Fatalf("cost=%v tokens=%v", st.cost, st.tokens)
	}
}
