// Package desk runs one disposable GPT-Live voice session over durable Hermes jobs.
package desk

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"thornhill/internal/events"
	"thornhill/internal/openairt"
	"thornhill/internal/store"
)

//go:embed prompt.md
var basePrompt string

// Dispatcher is what the desk's tools drive. Implemented by dispatch.Dispatcher.
type Dispatcher interface {
	Dispatch(ctx context.Context, name, task string) (store.Job, error)
	Cancel(ctx context.Context, ref string) (store.Job, error)
	Resume(ctx context.Context, ref string) (store.Job, error)
	Answer(ctx context.Context, ref, text string) (store.Job, error)
	DecideApproval(ctx context.Context, ref, approvalID, nonce, decision string) (store.Job, error)
	Rename(ctx context.Context, ref, newName string) (store.Job, error)
	Resolve(ctx context.Context, ref string) (store.Job, error)
	Active(ctx context.Context) ([]store.Job, error)
}

type Summaries interface {
	GetSummary(ctx context.Context, scope string) (string, time.Time, error)
	AddUsage(ctx context.Context, source string, in, out int64, estUSD float64) error
}

type attentionStore interface {
	ClaimPendingAttention(ctx context.Context, token string, limit int, lease time.Duration) ([]store.Attention, error)
	ReleaseAttentionClaim(ctx context.Context, token string) error
	MarkAttentionSpoken(ctx context.Context, token string, ids []int64) (int64, error)
}

type Deps struct {
	APIKey     string
	LiveWSURL  string
	SafetyID   string
	Dispatcher Dispatcher
	Store      Summaries
	Bus        *events.Bus
	Log        *slog.Logger
	FSMConfig  FSMConfig
	// PublishState is supplied by the gateway so a superseded desk cannot
	// publish a stale PARKED event after its replacement is already LIVE.
	PublishState    func(State, string)
	PublishBriefing func(kind string, payload any)
}

//go:embed voice.md
var voicePrompt string

// LiveSession is sent only to OpenAI. Defaults for both WebRTC allowlists
// are permissive, so send explicit empty arrays, even on a trusted tailnet.
func LiveSession(model, voice, reasoningModel string) map[string]any {
	return map[string]any{
		"model": model, "store": false, "instructions": voicePrompt,
		"audio": map[string]any{"output": map[string]string{"voice": voice}},
		"client": map[string]any{"data_channel": map[string][]string{
			"allowed_client_events": {}, "allowed_server_events": {},
		}},
		"delegation": map[string]any{
			"type": "responses",
			"responses": map[string]any{
				"model": reasoningModel, "instructions": basePrompt,
				"tools": toolset(), "tool_choice": "auto", "parallel_tool_calls": false,
				"reasoning": map[string]string{"effort": "medium"},
			},
		},
	}
}

type liveClient interface {
	Send(context.Context, any) error
	Read(context.Context) (openairt.ServerEvent, error)
	Close()
}

type toolBatch struct {
	calls   []openairt.FuncCall
	outputs []string
}

type delegation struct {
	responseID string
	calls      []openairt.FuncCall
}

type transcript struct {
	text strings.Builder
	last time.Time
}

// All per-session data except the FSM, admission lock and input channels is
// owned by the run loop. Losing the sideband ends this desk.
type Desk struct {
	Deps
	fsm       *FSM
	client    liveClient
	typed     chan string
	receipts  chan string
	admission sync.Mutex
	parking   bool

	seen          map[string]bool
	responses     map[string]*delegation
	completed     map[string]bool
	calls         map[string]bool
	toolResults   chan toolBatch
	toolsRunning  int
	continuation  bool
	input, output transcript
	seconds       float64

	attentionClaimToken string
	briefingID          string
	briefingRows        []int64
}

func New(d Deps) *Desk {
	return &Desk{Deps: d, fsm: NewFSM(d.FSMConfig),
		typed: make(chan string, 32), receipts: make(chan string, 8),
		seen: make(map[string]bool), responses: make(map[string]*delegation),
		completed: make(map[string]bool), calls: make(map[string]bool),
		toolResults: make(chan toolBatch, 1), attentionClaimToken: store.NewULID(),
	}
}

func (d *Desk) InjectUserText(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	select {
	case d.typed <- text:
	default:
		d.notice("Text queue is full. Please try again.")
	}
}

// A receipt only identifies a batch of displayed notices. It carries no
// approval ID, decision or authority.
func (d *Desk) AcknowledgeBriefing(id string) {
	select {
	case d.receipts <- id:
	default:
		d.notice("Could not mark the briefing as read. Please try again.")
	}
}

func (d *Desk) SetClientState(muted, hidden bool) {
	d.fsm.SetClientState(time.Now(), muted, hidden)
}

func (d *Desk) RequestPark() {
	d.admission.Lock()
	defer d.admission.Unlock()
	if d.parking {
		return
	}
	d.parking = true
	d.fsm.RequestPark(time.Now(), ParkExplicit)
	d.publishState(StateParking, string(ParkExplicit))
}

func (d *Desk) notice(msg string) {
	d.Bus.Publish(events.KindErrorVoice, "", map[string]string{"message": msg})
}

func (d *Desk) Run(ctx context.Context, sessionID string) (reason ParkReason, err error) {
	client, err := openairt.DialURL(ctx, d.APIKey, sessionID, d.LiveWSURL, d.SafetyID)
	// WebRTC creation bills 15 seconds up front even if attach fails.
	// Seed the cumulative counter so subsequent usage credits that amount.
	d.recordTime(ctx, 15)
	if err != nil {
		return ParkDisconnect, err
	}
	d.client = client
	return d.run(ctx)
}

func (d *Desk) run(ctx context.Context) (reason ParkReason, err error) {
	// Keep the sideband reader alive during bounded finalization, even after
	// replacement or shutdown cancels the tool and bus contexts.
	readCtx, stop := context.WithCancel(context.Background())
	incoming := make(chan openairt.ServerEvent, 64)
	go func() {
		defer close(incoming)
		for {
			ev, err := d.client.Read(readCtx)
			if err != nil {
				return
			}
			select {
			case incoming <- ev:
			case <-readCtx.Done():
				return
			}
		}
	}()
	ctx, cancel := context.WithCancel(ctx)
	closed := false
	defer func() {
		cancel()
		if !closed {
			d.finalize(incoming)
		}
		stop()
		d.client.Close()
		d.flushTranscripts(time.Now(), true)
		d.releaseAttentionClaim()
		d.admission.Lock()
		d.parking = true
		d.publishState(StateParked, string(reason))
		d.admission.Unlock()
	}()

	d.admission.Lock()
	if d.parking || ctx.Err() != nil {
		d.admission.Unlock()
		return ParkExplicit, nil
	}
	d.fsm.CallStarted(time.Now())
	d.publishState(StateLive, "")
	d.admission.Unlock()

	busCh := d.Bus.Subscribe(ctx, false)
	if err := d.welcome(ctx); err != nil {
		return ParkDisconnect, err
	}

	tick := time.NewTicker(150 * time.Millisecond)
	defer tick.Stop()
	retry := time.NewTicker(15 * time.Second)
	defer retry.Stop()
	for {
		// Do not mix typed messages into an unfinished function-result batch.
		var typed <-chan string
		if d.fsm.CanStartResponse() {
			typed = d.typed
		}
		select {
		case <-ctx.Done():
			return ParkExplicit, nil
		case ev, ok := <-incoming:
			if !ok {
				return ParkDisconnect, errors.New("live sideband lost before session.closed")
			}
			if ev.Type == "session.closed" {
				closed = true
				d.recordTime(ctx, ev.Usage.Seconds)
				if ev.Reason == "expired" {
					return ParkRollover, nil
				}
				if ev.Reason == "close_requested" || ev.Reason == "remote_hangup" {
					return ParkDisconnect, nil
				}
				return ParkDisconnect, errors.New("live session ended unexpectedly")
			}
			err = d.handleServer(ctx, ev)
		case batch := <-d.toolResults:
			err = d.finishToolBatch(ctx, batch)
		case text := <-typed:
			err = d.request(ctx, text)
		case id := <-d.receipts:
			err = d.markRead(ctx, id)
		case e, ok := <-busCh:
			if !ok {
				return ParkExplicit, nil
			}
			if inj, ok := announcementFor(e); ok {
				err = d.announce(ctx, inj)
				if err == nil {
					err = d.loadBriefing(ctx, false)
				}
			}
		case <-retry.C:
			// A previous desk may still have held the lease at startup.
			err = d.loadBriefing(ctx, true)
		case now := <-tick.C:
			d.flushTranscripts(now, false)
			if park, why, quiet := d.fsm.Tick(now); park {
				return why, nil
			} else if quiet {
				d.publishState(StateQuiet, "")
			}
		}
		if err != nil {
			return ParkDisconnect, err
		}
		if d.continuation && d.fsm.CanStartResponse() {
			if err = d.request(ctx, ""); err != nil {
				return ParkDisconnect, err
			}
		}
	}
}

func (d *Desk) finalize(incoming <-chan openairt.ServerEvent) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := d.client.Send(ctx, map[string]string{"type": "session.close", "event_id": store.NewULID()}); err == nil {
		for {
			select {
			case <-ctx.Done():
				d.Log.Warn("Live close timed out")
				return
			case ev, ok := <-incoming:
				if !ok {
					d.Log.Warn("Live closed without final usage")
					return
				}
				switch ev.Type {
				case "session.closed":
					d.recordTime(ctx, ev.Usage.Seconds)
					return
				case "session.input_transcript.delta", "session.output_transcript.delta", "session.usage.updated":
					_ = d.handleServer(ctx, ev)
				case "response.event":
					// Never execute a late action during shutdown.
					switch ev.Event.Type {
					case "response.completed", "response.failed", "response.incomplete", "response.cancelled":
						d.recordTokens(ctx, ev.Event)
					}
				}
			}
		}
	}
	d.Log.Warn("Live finalization unavailable")
}

func (d *Desk) item(ctx context.Context, item any) error {
	return d.client.Send(ctx, map[string]any{"type": "response.item.create", "event_id": store.NewULID(), "item": item})
}

// request is only for typed input and tool continuations. GPT-Live handles
// speech itself. Serialize both writes with the explicit Park button.
func (d *Desk) request(ctx context.Context, text string) error {
	d.admission.Lock()
	defer d.admission.Unlock()
	if d.parking || !d.fsm.TryStartResponse(time.Now()) {
		return nil
	}
	if text != "" {
		d.activity(time.Now())
		if err := d.item(ctx, map[string]any{"type": "message", "role": "user", "content": []map[string]string{
			{"type": "input_text", "text": text},
		}}); err != nil {
			return err
		}
	}
	d.continuation = false
	return d.client.Send(ctx, map[string]string{"type": "response.create", "event_id": store.NewULID()})
}

func (d *Desk) activity(now time.Time) {
	quiet := d.fsm.State() == StateQuiet
	d.fsm.SpeechActivity(now)
	if quiet && d.fsm.State() == StateLive {
		d.publishState(StateLive, "")
	}
}

func (d *Desk) handleServer(ctx context.Context, ev openairt.ServerEvent) error {
	if ev.ID != "" {
		if d.seen[ev.ID] {
			return nil
		}
		d.seen[ev.ID] = true
	}
	now := time.Now()
	switch ev.Type {
	case "session.input_transcript.delta", "session.output_transcript.delta":
		if ev.Delta == "" {
			return nil
		}
		d.activity(now)
		t := &d.input
		if ev.Type == "session.input_transcript.delta" {
			d.fsm.SpeechStarted(now)
		} else {
			t = &d.output
			d.fsm.AudioStarted(now)
		}
		t.text.WriteString(ev.Delta)
		t.last = now
		d.flushTranscripts(now, false)
	case "session.usage.updated":
		d.recordTime(ctx, ev.Usage.Seconds)
	case "response.event":
		return d.backend(ctx, ev.DelegationID, ev.Event)
	case "error":
		// Avoid logging a provider error message containing operator data.
		if ev.Error.Code == "responses_validation_failed" {
			return errors.New("live rejected the Responses configuration, check REASONING_MODEL and project access")
		}
		return errors.New("live rejected the session configuration or command")
	}
	return nil
}

// Live streams overlapping fragments without a turn-complete event.
// Keep the two speakers independent. A quiet interval is a caption boundary,
// never evidence of playback, operator intent, or consent.
func (d *Desk) flushTranscripts(now time.Time, force bool) {
	flush := func(t *transcript, kind string, stop func(time.Time)) {
		if t.last.IsZero() {
			return
		}
		ended := force || now.Sub(t.last) >= 750*time.Millisecond
		if !ended && t.text.Len() < 4096 {
			return
		}
		if text := strings.TrimSpace(t.text.String()); text != "" {
			d.Bus.Publish(kind, "", map[string]string{"text": text})
		}
		t.text.Reset()
		if ended {
			stop(now)
			t.last = time.Time{}
		}
	}
	flush(&d.input, events.KindTranscriptIn, d.fsm.SpeechStopped)
	flush(&d.output, events.KindTranscriptOut, d.fsm.AudioStopped)
}

func (d *Desk) recordTime(ctx context.Context, seconds float64) {
	if seconds <= d.seconds {
		return
	}
	// Live reports cumulative seconds, including silence. This desk never
	// requests standby. The ledger only estimates the active voice component.
	estimate := (seconds - d.seconds) * 0.05 / 60
	if err := d.Store.AddUsage(ctx, "live", 0, 0, estimate); err != nil {
		d.Log.Warn("Live usage write failed")
		return
	}
	d.seconds = seconds
}

func (d *Desk) recordTokens(ctx context.Context, ev openairt.ResponseEvent) {
	id, u := ev.Response.ID, ev.Response.Usage
	if id == "" || d.completed[id] {
		return
	}
	d.completed[id] = true
	if u.InputTokens+u.OutputTokens > 0 {
		if err := d.Store.AddUsage(ctx, "responses", u.InputTokens, u.OutputTokens, 0); err != nil {
			d.Log.Warn("Responses usage write failed")
		}
		d.Bus.Publish(events.KindUsage, "", u)
	}
}

func (d *Desk) backend(ctx context.Context, key string, ev openairt.ResponseEvent) error {
	r := d.responses[key]
	id := ev.Response.ID
	switch ev.Type {
	case "response.created":
		if id == "" || d.completed[id] {
			return nil
		}
		if r != nil {
			if r.responseID == id {
				return nil
			}
			return errors.New("ambiguous Live response ownership")
		}
		d.responses[key] = &delegation{responseID: id}
		d.fsm.ResponseStarted(time.Now())
	case "response.output_item.done":
		if ev.Item.Type != "function_call" {
			return nil
		}
		if ev.Item.Status != "" && ev.Item.Status != "completed" {
			return errors.New("unfinished Live tool item")
		}
		fc := ev.Item.FuncCall
		if fc.CallID == "" || fc.Name == "" {
			return errors.New("incomplete Live function call")
		}
		if d.calls[fc.CallID] {
			return nil
		}
		if r == nil {
			return errors.New("unmatched Live function call")
		}
		d.calls[fc.CallID] = true
		r.calls = append(r.calls, fc)
	case "response.completed", "response.failed", "response.incomplete", "response.cancelled":
		if r == nil || id != r.responseID {
			return nil
		}
		delete(d.responses, key)
		d.recordTokens(ctx, ev)
		if len(d.responses) == 0 {
			d.fsm.ResponseDone(time.Now())
		}
		if ev.Type != "response.completed" || (ev.Response.Status != "" && ev.Response.Status != "completed") {
			d.notice("The desk could not finish that request. Check the board before retrying.")
			return nil
		}
		d.admission.Lock()
		defer d.admission.Unlock()
		if !d.parking && len(r.calls) > 0 && ctx.Err() == nil {
			d.startToolBatch(ctx, r.calls)
		}
	case "error":
		return errors.New("delegated response failed")
	}
	return nil
}
func (d *Desk) startToolBatch(ctx context.Context, calls []openairt.FuncCall) {
	d.fsm.ToolPending(true)
	d.toolsRunning++
	batch := toolBatch{calls: append([]openairt.FuncCall(nil), calls...)}
	go func() {
		batch.outputs = make([]string, len(batch.calls))
		var wg sync.WaitGroup
		for i, fc := range batch.calls {
			wg.Add(1)
			go func(i int, fc openairt.FuncCall) {
				defer wg.Done()
				batch.outputs[i] = d.execTool(ctx, fc)
			}(i, fc)
		}
		wg.Wait()
		select {
		case d.toolResults <- batch:
		case <-ctx.Done():
		}
	}()
}

func (d *Desk) finishToolBatch(ctx context.Context, batch toolBatch) error {
	d.toolsRunning--
	d.fsm.ToolPending(d.toolsRunning > 0)
	for i, fc := range batch.calls {
		if err := d.item(ctx, map[string]string{
			"type": "function_call_output", "call_id": fc.CallID,
			"output": encodeFunctionOutput(fc, batch.outputs[i]),
		}); err != nil {
			return err
		}
	}
	// One continuation after all results. The loop waits for any overlapping
	// speech or other pending tools and suppresses continuations when parking.
	d.continuation = true
	return nil
}

type functionOutputEnvelope struct {
	Schema string          `json:"schema"`
	Tool   string          `json:"tool"`
	CallID string          `json:"call_id"`
	Result json.RawMessage `json:"result"`
}

func encodeFunctionOutput(fc openairt.FuncCall, output string) string {
	result := json.RawMessage(output)
	if !json.Valid(result) {
		result, _ = json.Marshal(output)
	}
	payload, err := json.Marshal(functionOutputEnvelope{
		Schema: "thornhill.function_output.v1",
		Tool:   fc.Name,
		CallID: fc.CallID,
		Result: result,
	})
	if err != nil {
		return `{"schema":"thornhill.function_output.v1","result":{"ok":false,"error":"output encoding failed"}}`
	}
	return string(payload)
}

func (d *Desk) publishState(s State, reason string) {
	if d.PublishState != nil {
		d.PublishState(s, reason)
		return
	}
	d.Bus.Publish(events.KindSessionState, "", map[string]string{"state": string(s), "reason": reason})
}

func firstLine(s string, n int) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	if runes := []rune(s); len(runes) > n {
		s = string(runes[:n]) + "…"
	}
	return s
}

// --- tools ---

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func toolset() []openairt.Tool {
	obj := func(props map[string]any, req []string) json.RawMessage {
		if req == nil {
			req = []string{}
		}
		return mustJSON(map[string]any{"type": "object", "properties": props, "required": req})
	}
	str := func(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
	return []openairt.Tool{
		{Type: "function", Name: "dispatch_job",
			Description: "Hand a task to a Hermes agent. Returns immediately with the job queued; results are announced later.",
			Parameters: obj(map[string]any{
				"name": str("Short memorable job name, 2-4 words, e.g. 'CVE triage sweep'"),
				"task": str("Complete task brief for the agent: goal, context, constraints, expected output."),
			}, []string{"name", "task"})},
		{Type: "function", Name: "job_status",
			Description: "Status of one job (by name) or, with no argument, the whole board.",
			Parameters:  obj(map[string]any{"job": str("Job name or id; omit for all active jobs")}, nil)},
		{Type: "function", Name: "answer_job",
			Description: "Route the operator's answer back to a job waiting in needs_input.",
			Parameters: obj(map[string]any{
				"job":    str("Job name or id"),
				"answer": str("The operator's answer, verbatim or lightly cleaned"),
			}, []string{"job", "answer"})},
		{Type: "function", Name: "resolve_approval",
			Description: "Resolve the oldest pending approval only after an explicit operator decision. Default yes/no to allow_once/deny_once. Use job or permanent scope only when explicitly requested; use use_safer_alternative to deny this mechanism and ask the agent to choose a safer native approach. Questions and uncertainty are not decisions.",
			Parameters: obj(map[string]any{
				"job":            str("Job name or id"),
				"approval_id":    str("Opaque approval ID from the pending approval; never read it aloud"),
				"decision_nonce": str("One-use nonce from the pending approval"),
				"decision": map[string]any{
					"type":        "string",
					"enum":        []string{"allow_once", "deny_once", "use_safer_alternative", "allow_session", "deny_session", "allow_always", "deny_always"},
					"description": "Canonical decision inferred from the operator's words",
				},
			}, []string{"job", "approval_id", "decision_nonce", "decision"})},
		{Type: "function", Name: "cancel_job",
			Description: "Cancel a queued or running job.",
			Parameters:  obj(map[string]any{"job": str("Job name or id")}, []string{"job"})},
		{Type: "function", Name: "resume_job",
			Description: "Safely resume a failed job or a job whose approval was parked unresolved. Thornhill stops any stale upstream run, reloads durable Hermes session history, verifies existing artifacts, and never replays a stale approval decision.",
			Parameters: obj(map[string]any{
				"job": str("Failed or parked-approval job name or id"),
			}, []string{"job"})},
		{Type: "function", Name: "rename_job",
			Description: "Rename a job when its topic has drifted or the operator asks.",
			Parameters: obj(map[string]any{
				"job":      str("Current job name or id"),
				"new_name": str("New short name"),
			}, []string{"job", "new_name"})},
		{Type: "function", Name: "park_session",
			Description: "Operator is stepping away ('hold on', 'I'll be back'). Ends the voice call; jobs keep running.",
			Parameters:  obj(map[string]any{}, nil)},
	}
}

type toolResult struct {
	OK      bool   `json:"ok"`
	Message string `json:"message,omitempty"`
	Job     any    `json:"job,omitempty"`
	Jobs    any    `json:"jobs,omitempty"`
}

func (d *Desk) execTool(ctx context.Context, fc openairt.FuncCall) string {
	d.Log.Debug("executing desk tool")
	var args struct {
		Name          string `json:"name"`
		Task          string `json:"task"`
		Job           string `json:"job"`
		Answer        string `json:"answer"`
		NewName       string `json:"new_name"`
		Decision      string `json:"decision"`
		ApprovalID    string `json:"approval_id"`
		DecisionNonce string `json:"decision_nonce"`
	}
	if fc.Arguments != "" {
		if err := json.Unmarshal([]byte(fc.Arguments), &args); err != nil {
			return marshal(toolResult{OK: false, Message: "bad arguments: " + err.Error()})
		}
	}
	fail := func(err error) string {
		if errors.Is(err, store.ErrAmbiguous) {
			return marshal(toolResult{OK: false, Message: "ambiguous job reference; ask the operator which one"})
		}
		if errors.Is(err, store.ErrNotFound) {
			return marshal(toolResult{OK: false, Message: "no such job"})
		}
		return marshal(toolResult{OK: false, Message: err.Error()})
	}

	switch fc.Name {
	case "dispatch_job":
		if strings.TrimSpace(args.Name) == "" || strings.TrimSpace(args.Task) == "" {
			return marshal(toolResult{OK: false, Message: "name and task are required"})
		}
		j, err := d.Dispatcher.Dispatch(ctx, args.Name, args.Task)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Job: brief(j)})
	case "job_status":
		if strings.TrimSpace(args.Job) == "" {
			js, err := d.Dispatcher.Active(ctx)
			if err != nil {
				return fail(err)
			}
			out := make([]any, 0, len(js))
			for _, j := range js {
				out = append(out, brief(j))
			}
			return marshal(toolResult{OK: true, Jobs: out})
		}
		j, err := d.Dispatcher.Resolve(ctx, args.Job)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Job: full(j)})
	case "answer_job":
		j, err := d.Dispatcher.Answer(ctx, args.Job, args.Answer)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Job: brief(j)})
	case "resolve_approval":
		j, err := d.Dispatcher.DecideApproval(ctx, args.Job, args.ApprovalID, args.DecisionNonce, args.Decision)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Message: "approval decision recorded", Job: full(j)})
	case "cancel_job":
		j, err := d.Dispatcher.Cancel(ctx, args.Job)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Job: brief(j)})
	case "resume_job":
		j, err := d.Dispatcher.Resume(ctx, args.Job)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Message: "job queued for verification-first safe resume", Job: brief(j)})
	case "rename_job":
		j, err := d.Dispatcher.Rename(ctx, args.Job, args.NewName)
		if err != nil {
			return fail(err)
		}
		return marshal(toolResult{OK: true, Job: brief(j)})
	case "park_session":
		d.RequestPark()
		return marshal(toolResult{OK: true, Message: "parking after current voice and tool output drain; jobs keep running"})
	default:
		return marshal(toolResult{OK: false, Message: "unknown tool " + fc.Name})
	}
}

func brief(j store.Job) map[string]any {
	return map[string]any{"name": j.DisplayName, "status": j.Status}
}

func full(j store.Job) map[string]any {
	m := brief(j)
	m["task"] = firstLine(j.Task, 200)
	if j.Question != "" {
		m["question"] = j.Question
	}
	if j.ResultDigest != "" {
		m["result"] = j.ResultDigest
	}
	if j.Error != "" {
		m["error"] = j.Error
	}
	if len(j.Approvals) > 0 {
		if j.Status == store.StatusParkedApproval {
			a := j.Approvals[0]
			m["parked_approval"] = map[string]any{
				"state": a.State, "description": a.Description, "command": a.Command,
				"pattern_keys": a.PatternKeys, "requested_at": a.RequestedAt,
				"parked_at": a.ParkedAt, "park_reason": a.ParkReason,
			}
			m["resume_required"] = "No decision was made. Resume the job; never resolve this stale approval record."
		} else {
			m["pending_approval"] = j.Approvals[0]
			m["approval_choices"] = []string{"allow_once", "deny_once", "use_safer_alternative", "allow_session", "deny_session", "allow_always", "deny_always"}
		}
	}
	if j.Progress != nil {
		m["progress"] = j.Progress
	}
	return m
}

func marshal(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return `{"ok":false,"message":"internal marshal error"}`
	}
	return string(b)
}
