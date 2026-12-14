// Package dispatch delivers events. One core (next) is driven in two ways: Run
// is a worker pool for long-lived processes, Drain is a bounded pass for
// platforms that only run code while a request is open.
package dispatch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaikrmen/hookrelay/internal/netguard"
	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const (
	maxDelay     = time.Hour
	pollInterval = time.Second
	// The lease outlives the attempt by this margin, which leaves time to record
	// the result.
	leaseMargin = 30 * time.Second
	// How much of a response is read before closing, so the connection can be
	// reused without letting a receiver stream data forever.
	maxResponseRead = 64 << 10
)

type Options struct {
	Workers   int
	Timeout   time.Duration
	BaseDelay time.Duration
}

// Counts are totals since this process started.
type Counts struct{ Delivered, Retried, Dead atomic.Int64 }

type Dispatcher struct {
	store  *store.Store
	client *http.Client
	log    *slog.Logger
	opts   Options
	wake   chan struct{}
	Counts Counts
}

func New(s *store.Store, guard netguard.Guard, log *slog.Logger, opts Options) *Dispatcher {
	return &Dispatcher{
		store:  s,
		client: guard.Client(opts.Timeout),
		log:    log,
		opts:   opts,
		wake:   make(chan struct{}, opts.Workers),
	}
}

// Notify wakes idle workers so that a new event does not wait for the next poll.
func (d *Dispatcher) Notify() {
	for range d.opts.Workers {
		select {
		case d.wake <- struct{}{}:
		default:
			return
		}
	}
}

// Run works until ctx is cancelled, then returns once running attempts finish.
func (d *Dispatcher) Run(ctx context.Context) {
	d.parallel(func() {
		for ctx.Err() == nil {
			worked, err := d.next(ctx, "")
			if err != nil && ctx.Err() == nil {
				d.log.Error("dispatch failed", "error", err)
			}
			if worked {
				continue
			}
			select {
			case <-ctx.Done():
			case <-d.wake:
			case <-time.After(pollInterval):
			}
		}
	})
}

// Drain delivers what is due and returns the number of attempts. It also waits
// for retries that fall inside the window, so one call can see a short outage
// through. No claim starts after the window, so the call ends within window plus
// one delivery timeout. An empty eventID means any event.
func (d *Dispatcher) Drain(ctx context.Context, eventID string, window time.Duration) (int, error) {
	stop := time.Now().Add(window)
	var attempts atomic.Int64
	var mu sync.Mutex
	var failures []error

	d.parallel(func() {
		for time.Now().Before(stop) {
			worked, err := d.next(ctx, eventID)
			if err == nil && worked {
				attempts.Add(1)
			}
			if err == nil && !worked {
				var more bool
				if more, err = d.waitForDue(ctx, eventID, stop); err == nil && !more {
					return
				}
			}
			if err != nil {
				mu.Lock()
				failures = append(failures, err)
				mu.Unlock()
				return
			}
		}
	})
	return int(attempts.Load()), errors.Join(failures...)
}

// waitForDue sleeps until something may be due and reports false when nothing
// will be before stop. What looks like a wait can be the lease of an attempt
// another worker is about to finish, so it looks again at least every second.
func (d *Dispatcher) waitForDue(ctx context.Context, eventID string, stop time.Time) (bool, error) {
	wait, pending, err := d.store.NextDue(ctx, eventID)
	if err != nil || !pending || time.Now().Add(wait).After(stop) {
		return false, err
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(min(wait+10*time.Millisecond, pollInterval)):
		return true, nil
	}
}

func (d *Dispatcher) parallel(work func()) {
	var wg sync.WaitGroup
	for range d.opts.Workers {
		wg.Go(work)
	}
	wg.Wait()
}

// next claims and attempts one delivery. It reports false when nothing was due.
func (d *Dispatcher) next(ctx context.Context, eventID string) (bool, error) {
	job, err := d.store.Claim(ctx, eventID, d.opts.Timeout+leaseMargin)
	if err != nil {
		return false, fmt.Errorf("claim delivery: %w", err)
	}
	if job == nil {
		return false, d.store.BuryAbandoned(ctx)
	}

	// A claimed delivery is always carried through, even during shutdown or when
	// the client that sent the event has gone away.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), d.opts.Timeout+leaseMargin/2)
	defer cancel()

	started := time.Now()
	outcome := d.decide(job, d.send(ctx, job))
	outcome.Duration = time.Since(started)
	recorded, err := d.store.Finish(ctx, job, outcome)
	if err != nil {
		return true, fmt.Errorf("record delivery %s: %w", job.ID, err)
	}
	if recorded {
		d.count(outcome.Status)
	}
	d.log.Info("delivery attempt",
		"delivery_id", job.ID, "event_id", job.EventID, "destination_id", job.DestinationID,
		"attempt", job.Attempt, "status", outcome.Status, "http_status", outcome.HTTPStatus,
		"error", outcome.Error, "recorded", recorded, "duration_ms", outcome.Duration.Milliseconds())
	return true, nil
}

type result struct {
	status int
	err    error
}

func (d *Dispatcher) send(ctx context.Context, job *store.Job) result {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, job.URL, bytes.NewReader(job.Payload))
	if err != nil {
		return result{err: errors.New("destination url is not valid")}
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "hookrelay/1")
	req.Header.Set("Hookrelay-Source", job.Source)
	req.Header.Set("Hookrelay-Attempt", strconv.Itoa(job.Attempt))
	// The id stays the same on every attempt, so receivers can drop duplicates.
	if err := signature.Sign(req.Header, job.Secret, job.EventID, time.Now(), job.Payload); err != nil {
		return result{err: err}
	}

	res, err := d.client.Do(req)
	if err != nil {
		// url.Error repeats the full URL, which may carry a token in its query.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return result{err: err}
	}
	defer res.Body.Close()
	_, _ = io.CopyN(io.Discard, res.Body, maxResponseRead)
	return result{status: res.StatusCode}
}

func (d *Dispatcher) decide(job *store.Job, r result) store.Outcome {
	o := store.Outcome{HTTPStatus: r.status}
	switch {
	case r.err != nil:
		o.Error = r.err.Error()
	case r.status < 200 || r.status > 299:
		o.Error = fmt.Sprintf("receiver answered %d", r.status)
	default:
		o.Status = store.StatusDelivered
		return o
	}

	permanent := errors.Is(r.err, netguard.ErrBlocked) || r.status == http.StatusGone
	if permanent || job.Attempt >= job.MaxAttempts {
		o.Status = store.StatusDead
		return o
	}
	o.Status = store.StatusPending
	o.RetryAfter = Backoff(d.opts.BaseDelay, job.Attempt, rand.Float64())
	return o
}

func (d *Dispatcher) count(status string) {
	switch status {
	case store.StatusDelivered:
		d.Counts.Delivered.Add(1)
	case store.StatusDead:
		d.Counts.Dead.Add(1)
	default:
		d.Counts.Retried.Add(1)
	}
}

// Backoff doubles the delay after each attempt up to an hour. Half of it is
// random, with jitter in [0, 1), so deliveries that failed together do not all
// return at the same moment.
func Backoff(base time.Duration, attempt int, jitter float64) time.Duration {
	delay := maxDelay
	if shift := attempt - 1; base < maxDelay>>shift {
		delay = base << shift
	}
	half := delay / 2
	return half + time.Duration(jitter*float64(half))
}
