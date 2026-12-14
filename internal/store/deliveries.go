package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

const (
	StatusPending   = "pending"
	StatusDelivered = "delivered"
	StatusDead      = "dead"
)

// ErrPayloadConflict means an event id was reused with a different body.
var ErrPayloadConflict = errors.New("event id was already used with a different payload")

// Event is the result of storing an incoming webhook.
type Event struct {
	ID         string
	Duplicate  bool
	Deliveries int
}

// AddEvent stores the event and one delivery per destination in a single
// transaction, so an accepted event can never lack its deliveries.
func (s *Store) AddEvent(ctx context.Context, source, externalID string, payload []byte, maxAttempts int) (Event, error) {
	var event Event
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO events (source, external_id, payload) VALUES ($1, $2, $3)
			ON CONFLICT (source, external_id) DO NOTHING
			RETURNING id::text`, source, externalID, payload).Scan(&event.ID)
		if errors.Is(err, pgx.ErrNoRows) {
			event.Duplicate = true
			return matchExisting(ctx, tx, source, externalID, payload, &event.ID)
		}
		if err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO deliveries (event_id, destination_id, max_attempts)
			SELECT $1, id, $2 FROM destinations WHERE source = $3`, event.ID, maxAttempts, source)
		event.Deliveries = int(tag.RowsAffected())
		return err
	})
	return event, err
}

func matchExisting(ctx context.Context, tx pgx.Tx, source, externalID string, payload []byte, id *string) error {
	var same bool
	err := tx.QueryRow(ctx, `
		SELECT id::text, payload = $3 FROM events WHERE source = $1 AND external_id = $2`,
		source, externalID, payload).Scan(id, &same)
	if err == nil && !same {
		return ErrPayloadConflict
	}
	return err
}

// Job is a claimed delivery. Attempt doubles as a fencing token: it only grows,
// so a worker that lost its lease cannot overwrite a newer attempt.
type Job struct {
	ID            string
	Attempt       int
	MaxAttempts   int
	EventID       string
	Source        string
	Payload       []byte
	DestinationID string
	URL           string
	Secret        string
}

// Claim leases the delivery that has been due the longest, or returns nil when
// nothing is due. An empty eventID means any event.
//
// SKIP LOCKED lets concurrent claimers pass each other instead of queueing. The
// CTE is materialized so that the planner cannot run the LIMIT 1 more than once.
func (s *Store) Claim(ctx context.Context, eventID string, lease time.Duration) (*Job, error) {
	var job Job
	var sealed []byte
	err := s.pool.QueryRow(ctx, `
		WITH due AS MATERIALIZED (
			SELECT id FROM deliveries
			WHERE status = 'pending' AND next_attempt_at <= now() AND attempts < max_attempts
			  AND ($1::uuid IS NULL OR event_id = $1::uuid)
			ORDER BY next_attempt_at
			LIMIT 1
			FOR UPDATE SKIP LOCKED
		)
		UPDATE deliveries d
		SET attempts = attempts + 1, next_attempt_at = now() + make_interval(secs => $2), updated_at = now()
		FROM due, events e, destinations t
		WHERE d.id = due.id AND e.id = d.event_id AND t.id = d.destination_id
		RETURNING d.id::text, d.attempts, d.max_attempts, e.id::text, e.source, e.payload, t.id::text, t.url, t.secret`,
		optional(eventID), lease.Seconds()).
		Scan(&job.ID, &job.Attempt, &job.MaxAttempts, &job.EventID, &job.Source, &job.Payload,
			&job.DestinationID, &job.URL, &sealed)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	job.Secret, err = s.box.Open(sealed)
	return &job, err
}

// Outcome is what an attempt decided about its delivery.
type Outcome struct {
	Status     string
	RetryAfter time.Duration
	HTTPStatus int
	Error      string
	Duration   time.Duration
}

// Finish records an outcome and adds it to the delivery's history. It reports
// false when the lease had expired and another worker owns the delivery now.
func (s *Store) Finish(ctx context.Context, job *Job, o Outcome) (bool, error) {
	tag, err := s.pool.Exec(ctx, `
		WITH finished AS (
			UPDATE deliveries
			SET status = $3, next_attempt_at = now() + make_interval(secs => $4),
			    last_status = $5, last_error = $6, updated_at = now()
			WHERE id = $1 AND attempts = $2 AND status = 'pending'
			RETURNING id, attempts, last_status, last_error
		)
		INSERT INTO attempts (delivery_id, number, http_status, error, duration_ms)
		SELECT id, attempts, last_status, last_error, $7 FROM finished`,
		job.ID, job.Attempt, o.Status, o.RetryAfter.Seconds(), o.HTTPStatus, o.Error, o.Duration.Milliseconds())
	return tag.RowsAffected() == 1, err
}

// BuryAbandoned dead-letters deliveries whose last allowed attempt never
// reported back, for example because the process was killed.
func (s *Store) BuryAbandoned(ctx context.Context) error {
	_, err := s.pool.Exec(ctx, `
		UPDATE deliveries
		SET status = 'dead', last_error = 'the final attempt was interrupted', updated_at = now()
		WHERE status = 'pending' AND attempts >= max_attempts AND next_attempt_at <= now()`)
	return err
}

// NextDue returns the wait until the next pending delivery, and false if there
// is none.
func (s *Store) NextDue(ctx context.Context, eventID string) (time.Duration, bool, error) {
	var seconds *float64
	err := s.pool.QueryRow(ctx, `
		SELECT extract(epoch FROM min(next_attempt_at) - now())::float8 FROM deliveries
		WHERE status = 'pending' AND ($1::uuid IS NULL OR event_id = $1::uuid)`, optional(eventID)).Scan(&seconds)
	if err != nil || seconds == nil {
		return 0, false, err
	}
	return max(0, time.Duration(*seconds*float64(time.Second))), true, nil
}

// Replay gives a dead delivery a new set of attempts. It raises the limit and
// leaves the counter alone, which keeps the fencing token monotonic.
func (s *Store) Replay(ctx context.Context, id string, extraAttempts int) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE deliveries
		SET status = 'pending', max_attempts = attempts + $2, next_attempt_at = now(), updated_at = now()
		WHERE id = $1 AND status = 'dead'`, id, extraAttempts)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

// Delivery is the read model for the admin API and the status page.
type Delivery struct {
	ID            string    `json:"id"`
	EventID       string    `json:"event_id"`
	ExternalID    string    `json:"external_id"`
	Source        string    `json:"source"`
	Destination   string    `json:"destination"`
	Status        string    `json:"status"`
	Attempts      int       `json:"attempts"`
	MaxAttempts   int       `json:"max_attempts"`
	LastStatus    int       `json:"last_http_status"`
	LastError     string    `json:"last_error"`
	NextAttemptAt time.Time `json:"next_attempt_at"`
	ReceivedAt    time.Time `json:"received_at"`
}

// Deliveries lists the newest first. Empty filters match everything.
func (s *Store) Deliveries(ctx context.Context, source, status string, limit int) ([]Delivery, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT d.id::text, e.id::text, e.external_id, e.source, t.name, d.status, d.attempts, d.max_attempts,
		       d.last_status, d.last_error, d.next_attempt_at, e.received_at
		FROM deliveries d JOIN events e ON e.id = d.event_id JOIN destinations t ON t.id = d.destination_id
		WHERE ($1::text IS NULL OR e.source = $1) AND ($2::text IS NULL OR d.status = $2)
		ORDER BY e.received_at DESC, e.id, t.name
		LIMIT $3`, optional(source), optional(status), limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByPos[Delivery])
}

// Attempt is one recorded try of a delivery.
type Attempt struct {
	DeliveryID string
	Number     int
	HTTPStatus int
	Error      string
	DurationMS int
	FinishedAt time.Time
}

// Attempts returns the history of the given deliveries, oldest first.
func (s *Store) Attempts(ctx context.Context, deliveryIDs []string) (map[string][]Attempt, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT delivery_id::text, number, http_status, error, duration_ms, finished_at
		FROM attempts WHERE delivery_id = ANY ($1::uuid[]) ORDER BY delivery_id, number`, deliveryIDs)
	if err != nil {
		return nil, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Attempt])
	history := make(map[string][]Attempt)
	for _, a := range list {
		history[a.DeliveryID] = append(history[a.DeliveryID], a)
	}
	return history, err
}

// Stats feeds the metrics endpoint.
type Stats struct {
	ByStatus   map[string]int
	OldestDue  time.Duration
	EventCount int
}

func (s *Store) Stats(ctx context.Context) (Stats, error) {
	stats := Stats{ByStatus: map[string]int{}}
	var pending, delivered, dead int
	var lag float64
	err := s.pool.QueryRow(ctx, `
		SELECT (SELECT count(*) FROM events),
		       count(*) FILTER (WHERE status = 'pending'),
		       count(*) FILTER (WHERE status = 'delivered'),
		       count(*) FILTER (WHERE status = 'dead'),
		       coalesce(extract(epoch FROM now() - min(next_attempt_at)
		           FILTER (WHERE status = 'pending' AND next_attempt_at <= now())), 0)::float8
		FROM deliveries`).Scan(&stats.EventCount, &pending, &delivered, &dead, &lag)
	stats.ByStatus[StatusPending] = pending
	stats.ByStatus[StatusDelivered] = delivered
	stats.ByStatus[StatusDead] = dead
	stats.OldestDue = time.Duration(lag * float64(time.Second))
	return stats, err
}

// HasRecentEvent tells the demo whether it needs to add traffic.
func (s *Store) HasRecentEvent(ctx context.Context, source string, within time.Duration) (bool, error) {
	var recent bool
	err := s.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM events WHERE source = $1 AND received_at > now() - make_interval(secs => $2))`,
		source, within.Seconds()).Scan(&recent)
	return recent, err
}

func optional(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}
