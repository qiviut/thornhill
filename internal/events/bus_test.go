package events

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func testLog() *slog.Logger {
	return slog.New(slog.NewTextHandler(testWriter{}, &slog.HandlerOptions{Level: slog.LevelError}))
}

type testWriter struct{}

func (testWriter) Write(p []byte) (int, error) { return len(p), nil }

type blockingPersister struct {
	once    sync.Once
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	events  []Event
}

func (p *blockingPersister) AppendEvent(ctx context.Context, e Event) error {
	p.once.Do(func() { close(p.entered) })
	select {
	case <-p.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	p.mu.Lock()
	p.events = append(p.events, e)
	p.mu.Unlock()
	return nil
}

func TestPublishFanoutAndReplay(t *testing.T) {
	b := NewBus(nil, testLog())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	early := b.Subscribe(ctx, false)
	b.Publish(KindJobQueued, "j1", map[string]string{"display_name": "alpha"})
	b.Publish(KindJobDone, "j1", nil)

	// Early subscriber sees both live.
	for _, want := range []string{KindJobQueued, KindJobDone} {
		select {
		case e := <-early:
			if e.Kind != want {
				t.Fatalf("want %s got %s", want, e.Kind)
			}
		case <-time.After(time.Second):
			t.Fatalf("timeout waiting for %s", want)
		}
	}

	// Late subscriber with replay sees the ring.
	late := b.Subscribe(ctx, true)
	var got []string
	deadline := time.After(time.Second)
	for len(got) < 2 {
		select {
		case e := <-late:
			got = append(got, e.Kind)
		case <-deadline:
			t.Fatalf("replay timeout, got %v", got)
		}
	}
	if got[0] != KindJobQueued || got[1] != KindJobDone {
		t.Fatalf("replay order wrong: %v", got)
	}
}

func TestSeqMonotonic(t *testing.T) {
	b := NewBus(nil, testLog())
	e1 := b.Publish(KindUsage, "", nil)
	e2 := b.Publish(KindUsage, "", nil)
	if e2.Seq <= e1.Seq {
		t.Fatalf("seq not monotonic: %d then %d", e1.Seq, e2.Seq)
	}
}

func TestLaggingSubscriberDoesNotBlockPublish(t *testing.T) {
	b := NewBus(nil, testLog())
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = b.Subscribe(ctx, false) // never drained

	done := make(chan struct{})
	go func() {
		for i := 0; i < 500; i++ { // > channel buffer, must not block
			b.Publish(KindUsage, "", nil)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("publish blocked on a lagging subscriber")
	}
}

func TestPublishDoesNotWaitForPersistenceAndCloseDrainsInOrder(t *testing.T) {
	p := &blockingPersister{entered: make(chan struct{}), release: make(chan struct{})}
	b := NewBus(p, testLog())
	published := make(chan struct{})
	go func() {
		b.Publish(KindJobQueued, "j1", nil)
		b.Publish(KindJobRunning, "j1", nil)
		close(published)
	}()
	select {
	case <-published:
	case <-time.After(time.Second):
		t.Fatal("Publish waited for blocked persistence")
	}
	select {
	case <-p.entered:
	case <-time.After(time.Second):
		t.Fatal("persistence worker did not start")
	}
	closed := make(chan error, 1)
	go func() { closed <- b.Close(context.Background()) }()
	select {
	case err := <-closed:
		t.Fatalf("Close returned before queued persistence drained: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(p.release)
	if err := <-closed; err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) != 2 || p.events[0].Kind != KindJobQueued || p.events[1].Kind != KindJobRunning {
		t.Fatalf("persisted events out of order: %+v", p.events)
	}
}

func TestSynchronousPublishWaitsBehindEarlierQueuedEvents(t *testing.T) {
	p := &blockingPersister{entered: make(chan struct{}), release: make(chan struct{})}
	b := NewBus(p, testLog())
	b.Publish(KindJobQueued, "j1", nil)
	select {
	case <-p.entered:
	case <-time.After(time.Second):
		t.Fatal("persistence worker did not start")
	}
	syncDone := make(chan struct{})
	go func() {
		b.PublishSync(KindSessionState, "", map[string]string{"state": "LIVE"})
		close(syncDone)
	}()
	select {
	case <-syncDone:
		t.Fatal("synchronous publish returned before earlier persistence completed")
	case <-time.After(20 * time.Millisecond):
	}
	close(p.release)
	select {
	case <-syncDone:
	case <-time.After(time.Second):
		t.Fatal("synchronous publish did not receive persistence acknowledgement")
	}
	if err := b.Close(context.Background()); err != nil {
		t.Fatal(err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.events) != 2 || p.events[0].Kind != KindJobQueued || p.events[1].Kind != KindSessionState {
		t.Fatalf("mixed persistence order = %+v", p.events)
	}
}

func TestUnsubscribeOnCancel(t *testing.T) {
	b := NewBus(nil, testLog())
	ctx, cancel := context.WithCancel(context.Background())
	ch := b.Subscribe(ctx, false)
	cancel()
	b.Publish(KindUsage, "", nil) // nudge the pump goroutine to observe cancel
	deadline := time.After(time.Second)
	for {
		select {
		case _, ok := <-ch:
			if !ok {
				return // closed as expected
			}
		case <-deadline:
			t.Fatal("subscriber channel not closed after cancel")
		}
	}
}

// A cancelled subscriber must stop the pump and deregister immediately. Falling
// through the cancellation branch spun the remaining replay against a dead
// context and left the subscription in the fan-out map until the next live event.
func TestCancelledSubscriberDeregistersDuringReplay(t *testing.T) {
	b := NewBus(nil, testLog())
	for range b.ringCap {
		b.Publish("job.progress", "j", map[string]string{"k": "v"})
	}

	ctx, cancel := context.WithCancel(context.Background())
	out := b.Subscribe(ctx, true)
	cancel()

	// Draining to close proves the pump returned rather than spinning.
	deadline := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-out:
			if !ok {
				goto closed
			}
		case <-deadline:
			t.Fatal("cancelled subscriber channel was never closed")
		}
	}
closed:
	for range 100 {
		b.mu.Lock()
		n := len(b.subs)
		b.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cancelled subscriber stayed registered in the fan-out map")
}

func TestBriefingIDsAreOnlyReplayedInMemory(t *testing.T) {
	p := &blockingPersister{entered: make(chan struct{}), release: make(chan struct{})}
	close(p.release)
	b := NewBus(p, testLog())
	b.Publish(KindBriefingPending, "", map[string]string{"id": "batch"})
	b.Publish(KindBriefingAcknowledged, "", map[string]string{"id": "batch"})
	b.Publish(KindJobDone, "job", nil)
	if err := b.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(p.events) != 1 || p.events[0].Kind != KindJobDone {
		t.Fatalf("persisted events: %+v", p.events)
	}
	stream := b.Subscribe(t.Context(), true)
	for _, kind := range []string{KindBriefingPending, KindBriefingAcknowledged, KindJobDone} {
		select {
		case ev := <-stream:
			if ev.Kind != kind {
				t.Errorf("want %s, got %s", kind, ev.Kind)
			}
		case <-time.After(time.Second):
			t.Fatal("missing replay")
		}
	}
}
