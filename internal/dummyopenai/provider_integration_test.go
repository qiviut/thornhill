//go:build integration

package dummyopenai_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"thornhill/internal/audio"
	"thornhill/internal/dummyopenai"
	"thornhill/internal/openairt"
)

func randomHex(t *testing.T, bytes int) string {
	t.Helper()
	raw := make([]byte, bytes)
	if _, err := rand.Read(raw); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(raw)
}

func TestProviderProcessConformance(t *testing.T) {
	t.Parallel()
	token := "dummy_" + randomHex(t, 32)
	binary := filepath.Join(t.TempDir(), "dummy-openai")
	build := exec.Command("go", "build", "-trimpath", "-o", binary, "../../cmd/dummy-openai")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build dummy provider: %v\n%s", err, out)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--listen", "127.0.0.1:0", "--token", token)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := make(chan error, 1)
	go func() { waited <- cmd.Wait() }()
	defer func() {
		if cmd.Process != nil {
			_ = cmd.Process.Signal(syscall.SIGTERM)
		}
		select {
		case err := <-waited:
			if err != nil && ctx.Err() == nil {
				t.Errorf("dummy provider exit: %v; stderr=%s", err, stderr.String())
			}
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			t.Error("dummy provider did not terminate after SIGTERM")
		}
	}()

	lineCh := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(stdout).ReadString('\n')
		lineCh <- strings.TrimSpace(line)
	}()
	var endpointLine string
	select {
	case endpointLine = <-lineCh:
	case <-time.After(10 * time.Second):
		t.Fatalf("provider readiness timeout; stderr=%s", stderr.String())
	}
	ep, err := dummyopenai.ParseEndpoint(endpointLine)
	if err != nil {
		t.Fatalf("parse endpoint %q: %v", endpointLine, err)
	}

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(ep.BaseURL + "/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("health status = %d", resp.StatusCode)
	}

	testLiveSession(t, ctx, client, ep, token)

	// The separate speech connection is for generating cached audio.
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	tts := audio.New(token, ep.RealtimeWSURL, "gpt-realtime-2.1-mini", "marin", t.TempDir(), log)
	wav, err := tts.Speak(ctx, "random-"+randomHex(t, 12))
	if err != nil || !bytes.HasPrefix(wav, []byte("RIFF")) {
		t.Fatalf("cached speech length=%d err=%v", len(wav), err)
	}

	for path, body := range map[string]string{
		"/v1/audio/speech":     `{"model":"dummy","voice":"dummy","input":"` + randomHex(t, 10) + `"}`,
		"/v1/chat/completions": `{"model":"dummy","messages":[{"role":"user","content":"` + randomHex(t, 10) + `"}]}`,
	} {
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, ep.BaseURL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp, requestErr := client.Do(req)
		if requestErr != nil {
			t.Fatal(requestErr)
		}
		var payload any
		if path == "/v1/chat/completions" {
			requestErr = json.NewDecoder(resp.Body).Decode(&payload)
		} else {
			_, requestErr = io.ReadAll(resp.Body)
		}
		resp.Body.Close()
		if requestErr != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s status=%d err=%v", path, resp.StatusCode, requestErr)
		}
	}
}

func testLiveSession(t *testing.T, ctx context.Context, client *http.Client, ep dummyopenai.Endpoint, token string) {
	t.Helper()
	payload := `{
		"session":{"model":"gpt-live-1.2","delegation":{"type":"responses","responses":{"model":"gpt-6.3-astra"}}},
		"transport":{"type":"webrtc","sdp":"v=0\r\ns=random-` + randomHex(t, 12) + `\r\n"}
	}`
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, ep.BaseURL+"/v1/live/sessions", strings.NewReader(payload))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var answer struct {
		Session   struct{ ID string }
		Transport struct{ Type, SDP string }
	}
	err = json.NewDecoder(resp.Body).Decode(&answer)
	resp.Body.Close()
	id := answer.Session.ID
	if err != nil || resp.StatusCode != http.StatusCreated || !strings.HasPrefix(id, "live_dummy_") ||
		answer.Transport.Type != "webrtc" || !strings.HasPrefix(answer.Transport.SDP, "v=0") {
		t.Fatalf("create Live session status=%d answer=%+v err=%v", resp.StatusCode, answer, err)
	}

	if unauth, err := openairt.DialURL(ctx, "incorrect", id, ep.LiveWSURL, "test"); err == nil {
		unauth.Close()
		t.Fatal("attached with an invalid token")
	}
	live, err := openairt.DialURL(ctx, token, id, ep.LiveWSURL, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer live.Close()
	send := func(event map[string]any) {
		t.Helper()
		if err := live.Send(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	read := func(want string) openairt.ServerEvent {
		t.Helper()
		ev, err := live.Read(ctx)
		if err != nil || ev.Type != want || ev.ID == "" {
			t.Fatalf("expected %q, got %q with id=%q err=%v", want, ev.Type, ev.ID, err)
		}
		return ev
	}
	// The sideband can accept commands immediately after attach.
	send(map[string]any{
		"type": "response.item.create",
		"item": map[string]any{
			"type": "message", "role": "user",
			"content": []map[string]string{{"type": "input_text", "text": "random-" + randomHex(t, 16)}},
		},
	})
	// A queued item should not start a response before response.create.
	commentID := "comment_" + randomHex(t, 8)
	send(map[string]any{
		"type": "session.commentary.append", "event_id": commentID,
		"delegation_id": nil, "content": "ready",
	})
	var ack struct {
		ClientEventID string `json:"client_event_id"`
	}
	if err := json.Unmarshal(read("session.commentary.appended").Raw, &ack); err != nil || ack.ClientEventID != commentID {
		t.Fatalf("unexpected commentary acknowledgment: %+v err=%v", ack, err)
	}

	send(map[string]any{"type": "response.create", "event_id": "create_" + randomHex(t, 8)})
	var created struct {
		Delegation struct {
			ID, Target string
			ResponseID string `json:"response_id"`
		}
	}
	if err := json.Unmarshal(read("session.delegation.created").Raw, &created); err != nil {
		t.Fatal(err)
	}
	d := created.Delegation
	if d.ID == "" || d.Target != "responses" || d.ResponseID == "" {
		t.Fatalf("invalid delegation: %+v", d)
	}
	for _, want := range []string{"response.created", "response.completed"} {
		envelope := read("response.event")
		response := envelope.Event.Response
		if envelope.DelegationID != d.ID || envelope.Event.Type != want || response.ID != d.ResponseID {
			t.Fatalf("expected %q for %+v, got %+v", want, d, envelope)
		}
		if want == "response.completed" && (response.Status != "completed" ||
			response.Usage.InputTokens != 1 || response.Usage.OutputTokens != 1) {
			t.Fatalf("invalid completed response: %+v", response)
		}
	}
	if delta := read("session.output_transcript.delta").Delta; delta != "deterministic dummy response" {
		t.Fatalf("transcript = %q", delta)
	}

	send(map[string]any{"type": "session.close"})
	closed := read("session.closed")
	if closed.Reason != "close_requested" || closed.Usage.Seconds != 1 {
		t.Fatalf("unexpected Live closure: %+v", closed)
	}
	if reopened, err := openairt.DialURL(ctx, token, id, ep.LiveWSURL, "test"); err == nil {
		reopened.Close()
		t.Fatal("reattached to closed session")
	}
}
