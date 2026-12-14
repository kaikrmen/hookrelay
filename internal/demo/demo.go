// Package demo fills the public status page. It registers one source with three
// receivers hosted by this same service, reached through the normal delivery
// path: one healthy, one that fails twice before it recovers, one always down.
package demo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const (
	Source       = "demo"
	ReceiverPath = "POST /demo/receivers/{name}"

	interval         = time.Hour
	recoversOn       = 3
	maxReceivedBytes = 4 << 10
)

// Receivers are in the order of their desks on the status page.
var Receivers = []string{"warehouse", "crm-flaky", "erp-offline"}

// Desk returns the position of a receiver on the status page.
func Desk(receiver string) int { return slices.Index(Receivers, receiver) }

var samples = []struct{ kind, body string }{
	{"order-paid", `{"type":"order.paid","order":"A-1041","total":129.5,"currency":"EUR"}`},
	{"stock-low", `{"type":"stock.low","sku":"LAMP-07","left":3}`},
	{"order-shipped", `{"type":"order.shipped","order":"A-1038","carrier":"post"}`},
}

type Demo struct {
	store       *store.Store
	publicURL   string
	maxAttempts int
}

func New(s *store.Store, publicURL string, maxAttempts int) *Demo {
	return &Demo{store: s, publicURL: publicURL, maxAttempts: maxAttempts}
}

// Seed registers the demo routes and adds events if there were none in the last
// hour. It is safe to run repeatedly and from several instances.
func (d *Demo) Seed(ctx context.Context) error {
	if err := d.store.CreateSource(ctx, Source, signature.NewSecret()); err != nil && !errors.Is(err, store.ErrExists) {
		return fmt.Errorf("demo source: %w", err)
	}
	for _, name := range Receivers {
		target := store.Destination{Source: Source, Name: name, URL: d.publicURL + "/demo/receivers/" + name}
		_, err := d.store.CreateDestination(ctx, target, signature.NewSecret())
		if errors.Is(err, store.ErrExists) {
			err = d.store.SetDestinationURL(ctx, Source, name, target.URL)
		}
		if err != nil {
			return fmt.Errorf("demo destination: %w", err)
		}
	}

	recent, err := d.store.HasRecentEvent(ctx, Source, interval)
	if err != nil || recent {
		return err
	}
	// The hour is part of the id, so two instances starting together add the
	// same events and the second set is dropped as duplicates.
	hour := time.Now().UTC().Format("0102-15h")
	for _, sample := range samples {
		if _, err := d.store.AddEvent(ctx, Source, sample.kind+"-"+hour, []byte(sample.body), d.maxAttempts); err != nil {
			return fmt.Errorf("demo event: %w", err)
		}
	}
	return nil
}

// Receiver plays the other side: it verifies the signature as a real consumer
// would, then answers according to its name.
func (d *Demo) Receiver(w http.ResponseWriter, r *http.Request) {
	envelope, err := signature.Parse(r.Header, time.Now())
	if err != nil {
		http.Error(w, err.Error(), http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxReceivedBytes))
	if err != nil {
		http.Error(w, "body is too large", http.StatusRequestEntityTooLarge)
		return
	}
	secret, err := d.store.DestinationSecret(r.Context(), Source, r.PathValue("name"))
	if err != nil || envelope.Verify(secret, body) != nil {
		http.Error(w, signature.ErrMismatch.Error(), http.StatusUnauthorized)
		return
	}

	attempt, _ := strconv.Atoi(r.Header.Get("Hookrelay-Attempt"))
	switch name := r.PathValue("name"); {
	case name == "erp-offline", name == "crm-flaky" && attempt < recoversOn:
		w.WriteHeader(http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
