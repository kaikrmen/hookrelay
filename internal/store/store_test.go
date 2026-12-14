package store_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/kaikrmen/hookrelay/internal/store"
	"github.com/kaikrmen/hookrelay/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

var ctx = context.Background()

// setup returns a store with one source, "shop", and the given destinations.
func setup(t *testing.T, destinations ...string) (*store.Store, *pgxpool.Pool) {
	t.Helper()
	s, db := testdb.New(t)
	must(t, s.CreateSource(ctx, "shop", "whsec_c2hvcA=="))
	for _, name := range destinations {
		_, err := s.CreateDestination(ctx, store.Destination{Source: "shop", Name: name, URL: "https://example.com/" + name}, "whsec_ZGVzdA==")
		must(t, err)
	}
	return s, db
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func addEvent(t *testing.T, s *store.Store, id string, maxAttempts int) store.Event {
	t.Helper()
	event, err := s.AddEvent(ctx, "shop", id, []byte(`{}`), maxAttempts)
	must(t, err)
	return event
}

func claim(t *testing.T, s *store.Store, lease time.Duration) *store.Job {
	t.Helper()
	job, err := s.Claim(ctx, "", lease)
	must(t, err)
	if job == nil {
		t.Fatal("nothing to claim")
	}
	return job
}

func TestConcurrentDuplicatesAreStoredOnce(t *testing.T) {
	s, _ := setup(t, "a", "b")
	var wg sync.WaitGroup
	var mu sync.Mutex
	first, ids := 0, map[string]bool{}
	for range 12 {
		wg.Go(func() {
			event, err := s.AddEvent(ctx, "shop", "evt_1", []byte(`{}`), 3)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			ids[event.ID] = true
			if !event.Duplicate {
				first++
			}
		})
	}
	wg.Wait()
	list, err := s.Deliveries(ctx, "", "", 100)
	must(t, err)
	if first != 1 || len(ids) != 1 || len(list) != 2 {
		t.Fatalf("stored %d times, %d ids, %d deliveries", first, len(ids), len(list))
	}
}

func TestReusedIDWithAnotherPayloadIsRejected(t *testing.T) {
	s, _ := setup(t)
	addEvent(t, s, "evt_1", 3)
	_, err := s.AddEvent(ctx, "shop", "evt_1", []byte(`{"changed":true}`), 3)
	if !errors.Is(err, store.ErrPayloadConflict) {
		t.Fatalf("error = %v", err)
	}
}

func TestConcurrentClaimsNeverShareADelivery(t *testing.T) {
	s, _ := setup(t, "a")
	for _, id := range []string{"1", "2", "3", "4", "5", "6"} {
		addEvent(t, s, id, 3)
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	seen := map[string]int{}
	for range 6 {
		wg.Go(func() {
			for {
				job, err := s.Claim(ctx, "", time.Minute)
				if err != nil {
					t.Error(err)
				}
				if err != nil || job == nil {
					return
				}
				mu.Lock()
				seen[job.ID]++
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(seen) != 6 {
		t.Fatalf("%d deliveries were claimed, want 6", len(seen))
	}
	for id, times := range seen {
		if times != 1 {
			t.Errorf("%s was claimed %d times", id, times)
		}
	}
}

func TestAWorkerThatLostItsLeaseCannotOverwrite(t *testing.T) {
	s, _ := setup(t, "a")
	addEvent(t, s, "evt_1", 3)
	slow := claim(t, s, 0)
	current := claim(t, s, time.Minute)
	if slow.ID != current.ID || current.Attempt != 2 {
		t.Fatalf("the expired lease was not claimed again: %+v", current)
	}
	recorded, err := s.Finish(ctx, slow, store.Outcome{Status: store.StatusDead})
	must(t, err)
	if recorded {
		t.Fatal("the late worker overwrote the newer attempt")
	}
	recorded, err = s.Finish(ctx, current, store.Outcome{Status: store.StatusDelivered})
	must(t, err)
	if !recorded {
		t.Fatal("the current worker could not record its result")
	}
}

func TestEveryRecordedAttemptStaysInTheHistory(t *testing.T) {
	s, _ := setup(t, "a")
	addEvent(t, s, "evt_1", 3)
	late := claim(t, s, 0)
	first := claim(t, s, time.Minute)
	_, err := s.Finish(ctx, late, store.Outcome{Status: store.StatusPending, HTTPStatus: 500})
	must(t, err)
	_, err = s.Finish(ctx, first, store.Outcome{Status: store.StatusPending, HTTPStatus: 503, Error: "receiver answered 503", Duration: 40 * time.Millisecond})
	must(t, err)
	_, err = s.Finish(ctx, claim(t, s, time.Minute), store.Outcome{Status: store.StatusDelivered, HTTPStatus: 204})
	must(t, err)

	history, err := s.Attempts(ctx, []string{first.ID})
	must(t, err)
	got := history[first.ID]
	if len(got) != 2 || got[0].Number != 2 || got[0].HTTPStatus != 503 || got[0].DurationMS != 40 || got[1].HTTPStatus != 204 {
		t.Fatalf("history = %+v", got)
	}
}

func TestInterruptedFinalAttemptIsBuriedAndCanBeReplayed(t *testing.T) {
	s, _ := setup(t, "a")
	addEvent(t, s, "evt_1", 1)
	lost := claim(t, s, 0)

	job, err := s.Claim(ctx, "", time.Minute)
	must(t, err)
	if job != nil {
		t.Fatal("claimed beyond the attempt limit")
	}
	must(t, s.BuryAbandoned(ctx))
	dead, err := s.Deliveries(ctx, "shop", store.StatusDead, 10)
	must(t, err)
	if len(dead) != 1 {
		t.Fatalf("%d dead deliveries, want 1", len(dead))
	}

	must(t, s.Replay(ctx, dead[0].ID, 2))
	if err := s.Replay(ctx, dead[0].ID, 2); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("replaying a pending delivery: %v", err)
	}
	again := claim(t, s, time.Minute)
	if again.Attempt != 2 || again.MaxAttempts != 3 {
		t.Fatalf("after replay: attempt %d of %d", again.Attempt, again.MaxAttempts)
	}
	if recorded, _ := s.Finish(ctx, lost, store.Outcome{Status: store.StatusDead}); recorded {
		t.Fatal("a result from before the replay was accepted")
	}
}

func TestSecretsAreEncryptedAtRest(t *testing.T) {
	s, db := setup(t, "a")
	var stored []byte
	must(t, db.QueryRow(ctx, `SELECT secret FROM sources WHERE name = 'shop'`).Scan(&stored))
	if bytes.Contains(stored, []byte("whsec_")) {
		t.Fatal("the secret is stored in plain text")
	}
	secret, err := s.SourceSecret(ctx, "shop")
	must(t, err)
	if secret != "whsec_c2hvcA==" {
		t.Fatalf("secret = %q", secret)
	}
}

// A pooler in transaction mode can move a client to another server connection
// between transactions, so nothing may depend on state left in the session.
func TestNoSessionStateIsLeftBehind(t *testing.T) {
	s, db := setup(t, "a")
	addEvent(t, s, "evt_1", 3)
	claim(t, s, time.Minute)
	_, err := db.Exec(ctx, `CREATE TABLE seen AS SELECT 0 AS statements, 0 AS locks`)
	must(t, err)

	// The trigger looks at the session from the inside, on the store's connections.
	_, err = db.Exec(ctx, `
		CREATE FUNCTION note_session() RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
			UPDATE seen SET
				statements = statements + (SELECT count(*) FROM pg_prepared_statements),
				locks = locks + (SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND pid = pg_backend_pid());
			RETURN NULL;
		END $$;
		CREATE TRIGGER note AFTER INSERT ON events EXECUTE FUNCTION note_session();`)
	must(t, err)
	for _, id := range []string{"evt_2", "evt_3", "evt_4"} {
		addEvent(t, s, id, 3)
	}
	var statements, locks int
	must(t, db.QueryRow(ctx, `SELECT statements, locks FROM seen`).Scan(&statements, &locks))
	if statements != 0 || locks != 0 {
		t.Fatalf("%d prepared statements and %d advisory locks were left in the session", statements, locks)
	}
}
