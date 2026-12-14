package dispatch_test

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaikrmen/hookrelay/internal/dispatch"
	"github.com/kaikrmen/hookrelay/internal/netguard"
	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
	"github.com/kaikrmen/hookrelay/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

var (
	ctx         = context.Background()
	development = netguard.Guard{AllowLocal: true}
	production  = netguard.Guard{}
	secret      = signature.NewSecret()
)

type fixture struct {
	*testing.T
	store     *store.Store
	baseDelay time.Duration
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	s, _ := testdb.New(t)
	if err := s.CreateSource(ctx, "shop", secret); err != nil {
		t.Fatal(err)
	}
	return fixture{t, s, 20 * time.Millisecond}
}

// receiver registers a destination served by h.
func (f fixture) receiver(h http.HandlerFunc) {
	f.Helper()
	server := httptest.NewServer(h)
	f.Cleanup(server.Close)
	f.destination(server.URL + "/hook?token=very-private")
}

func (f fixture) destination(url string) {
	f.Helper()
	if _, err := f.store.CreateDestination(ctx, store.Destination{Source: "shop", Name: "receiver", URL: url}, secret); err != nil {
		f.Fatal(err)
	}
}

func (f fixture) event(id string, maxAttempts int) string {
	f.Helper()
	event, err := f.store.AddEvent(ctx, "shop", id, []byte(`{"n":1}`), maxAttempts)
	if err != nil {
		f.Fatal(err)
	}
	return event.ID
}

func (f fixture) dispatcher(guard netguard.Guard) *dispatch.Dispatcher {
	return dispatch.New(f.store, guard, slog.New(slog.NewTextHandler(io.Discard, nil)),
		dispatch.Options{Workers: 2, Timeout: 500 * time.Millisecond, BaseDelay: f.baseDelay})
}

func (f fixture) drain(guard netguard.Guard, window time.Duration) int {
	f.Helper()
	attempts, err := f.dispatcher(guard).Drain(ctx, "", window)
	if err != nil {
		f.Fatal(err)
	}
	return attempts
}

func (f fixture) only() store.Delivery {
	f.Helper()
	list, err := f.store.Deliveries(ctx, "", "", 10)
	if err != nil || len(list) != 1 {
		f.Fatalf("deliveries = %v, error = %v", list, err)
	}
	return list[0]
}

func TestDeliveryIsSignedForTheReceiver(t *testing.T) {
	f := newFixture(t)
	var problem atomic.Value
	var id atomic.Value
	f.receiver(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		envelope, err := signature.Parse(r.Header, time.Now())
		if err == nil {
			err = envelope.Verify(secret, body)
		}
		if err != nil || string(body) != `{"n":1}` {
			problem.Store("the receiver could not verify the request")
		}
		id.Store(envelope.ID)
	})
	eventID := f.event("evt_1", 3)
	f.drain(development, time.Second)
	if p := problem.Load(); p != nil {
		t.Fatal(p)
	}
	if d := f.only(); d.Status != store.StatusDelivered || d.Attempts != 1 || id.Load() != eventID {
		t.Fatalf("delivery = %+v, webhook id = %v", d, id.Load())
	}
}

func TestDrainSeesAShortOutageThrough(t *testing.T) {
	f := newFixture(t)
	var calls atomic.Int32
	f.receiver(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) < 3 {
			w.WriteHeader(http.StatusBadGateway)
		}
	})
	f.event("evt_1", 5)
	if attempts := f.drain(development, 5*time.Second); attempts != 3 {
		t.Fatalf("%d attempts, want 3", attempts)
	}
	if d := f.only(); d.Status != store.StatusDelivered {
		t.Fatalf("delivery = %+v", d)
	}
}

func TestDrainLeavesLaterRetriesForTheNextCall(t *testing.T) {
	f := newFixture(t)
	f.baseDelay = time.Hour
	f.receiver(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	f.event("evt_1", 5)
	if attempts := f.drain(development, time.Second); attempts != 1 {
		t.Fatalf("%d attempts, want 1", attempts)
	}
	if d := f.only(); d.Status != store.StatusPending || d.LastStatus != 500 {
		t.Fatalf("delivery = %+v", d)
	}
}

func TestAttemptsRunOutIntoTheDeadLetterState(t *testing.T) {
	f := newFixture(t)
	f.receiver(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) })
	f.event("evt_1", 3)
	f.drain(development, 5*time.Second)
	if d := f.only(); d.Status != store.StatusDead || d.Attempts != 3 || d.LastError != "receiver answered 500" {
		t.Fatalf("delivery = %+v", d)
	}
}

func TestPermanentFailuresAreNotRetried(t *testing.T) {
	t.Run("410 Gone", func(t *testing.T) {
		f := newFixture(t)
		f.receiver(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusGone) })
		f.event("evt_1", 5)
		f.drain(development, time.Second)
		if d := f.only(); d.Status != store.StatusDead || d.Attempts != 1 {
			t.Fatalf("delivery = %+v", d)
		}
	})
	t.Run("internal address", func(t *testing.T) {
		f := newFixture(t)
		f.receiver(func(http.ResponseWriter, *http.Request) { t.Error("the request reached an internal address") })
		f.event("evt_1", 5)
		f.drain(production, time.Second)
		if d := f.only(); d.Status != store.StatusDead || d.Attempts != 1 || !strings.Contains(d.LastError, "not allowed") {
			t.Fatalf("delivery = %+v", d)
		}
	})
}

func TestErrorsDoNotRevealTheDestinationURL(t *testing.T) {
	f := newFixture(t)
	f.baseDelay = time.Hour
	f.receiver(func(http.ResponseWriter, *http.Request) { time.Sleep(700 * time.Millisecond) })
	f.event("evt_1", 2)
	f.drain(development, time.Second)
	if d := f.only(); d.Status != store.StatusPending || d.LastError == "" || strings.Contains(d.LastError, "very-private") {
		t.Fatalf("delivery = %+v", d)
	}
}

func TestDrainOfOneEventIgnoresTheOthers(t *testing.T) {
	f := newFixture(t)
	f.receiver(func(http.ResponseWriter, *http.Request) {})
	f.event("evt_1", 3)
	wanted := f.event("evt_2", 3)
	attempts, err := f.dispatcher(development).Drain(ctx, wanted, time.Second)
	if err != nil || attempts != 1 {
		t.Fatalf("attempts = %d, error = %v", attempts, err)
	}
	pending, err := f.store.Deliveries(ctx, "", store.StatusPending, 10)
	if err != nil || len(pending) != 1 || pending[0].EventID == wanted {
		t.Fatalf("pending = %+v, error = %v", pending, err)
	}
}

func TestDrainDoesNotWaitForAnotherWorkersLease(t *testing.T) {
	f := newFixture(t)
	f.receiver(func(http.ResponseWriter, *http.Request) { time.Sleep(100 * time.Millisecond) })
	f.event("evt_1", 3)
	started := time.Now()
	f.drain(development, 45*time.Second)
	if took := time.Since(started); took > 5*time.Second {
		t.Fatalf("the idle worker slept for %s", took)
	}
}

func TestWorkerFinishesRunningAttemptsOnShutdown(t *testing.T) {
	f := newFixture(t)
	started := make(chan struct{})
	f.receiver(func(http.ResponseWriter, *http.Request) {
		close(started)
		time.Sleep(200 * time.Millisecond)
	})
	d := f.dispatcher(development)
	running, stop := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		d.Run(running)
		close(stopped)
	}()
	f.event("evt_1", 3)
	d.Notify()

	<-started
	stop()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("the worker did not stop")
	}
	if got := f.only(); got.Status != store.StatusDelivered {
		t.Fatalf("delivery = %+v", got)
	}
}

func TestBackoff(t *testing.T) {
	cases := []struct {
		attempt  int
		jitter   float64
		expected time.Duration
	}{
		{1, 0, 5 * time.Second},
		{1, 0.5, 7500 * time.Millisecond},
		{2, 0, 10 * time.Second},
		{4, 0, 40 * time.Second},
		{50, 0, 30 * time.Minute},
	}
	for _, c := range cases {
		if got := dispatch.Backoff(10*time.Second, c.attempt, c.jitter); got != c.expected {
			t.Errorf("attempt %d, jitter %.1f: %s, want %s", c.attempt, c.jitter, got, c.expected)
		}
	}
	if got := dispatch.Backoff(time.Hour, 30, 0.999); got > time.Hour || got < 30*time.Minute {
		t.Errorf("a large base overflowed: %s", got)
	}
}
