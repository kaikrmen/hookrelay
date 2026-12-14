package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"time"

	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const (
	maxEventBytes = 256 << 10
	// New claims stop after this long, so ingest takes at most this plus one
	// delivery timeout.
	ingestWindow = 2 * time.Second
	// How long one call to the dispatch endpoint keeps working.
	dispatchWindow = 45 * time.Second
)

func (s *Server) ingest(w http.ResponseWriter, r *http.Request) {
	// Cheap checks come first: an unsigned or stale request costs no query.
	envelope, err := signature.Parse(r.Header, time.Now())
	if err != nil {
		writeError(w, http.StatusUnauthorized, err.Error())
		return
	}
	if mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err != nil || mediaType != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "content type must be application/json")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxEventBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "event is larger than 256 KiB")
			return
		}
		writeError(w, http.StatusBadRequest, "could not read the body")
		return
	}

	source := r.PathValue("source")
	secret, err := s.store.SourceSecret(r.Context(), source)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.fail(w, err)
		return
	}
	// An unknown source gets the same answer as a bad signature, so the endpoint
	// does not reveal which sources exist.
	if err != nil || envelope.Verify(secret, body) != nil {
		writeError(w, http.StatusUnauthorized, signature.ErrMismatch.Error())
		return
	}
	if !json.Valid(body) {
		writeError(w, http.StatusBadRequest, "body is not valid JSON")
		return
	}

	event, err := s.store.AddEvent(r.Context(), source, envelope.ID, body, s.opts.MaxAttempts)
	if err != nil {
		s.fail(w, err)
		return
	}
	if !event.Duplicate {
		s.startDelivery(r.Context(), event.ID)
	}
	status := http.StatusAccepted
	if event.Duplicate {
		status = http.StatusOK
	}
	writeJSON(w, status, map[string]any{
		"event_id": event.ID, "duplicate": event.Duplicate, "deliveries": event.Deliveries,
	})
}

// startDelivery never changes the response: the event is stored, and a failed
// attempt is retried like any other.
func (s *Server) startDelivery(ctx context.Context, eventID string) {
	if !s.opts.AttemptOnIngest {
		s.dispatcher.Notify()
		return
	}
	if _, err := s.dispatcher.Drain(ctx, eventID, ingestWindow); err != nil {
		s.log.Error("first attempt failed", "event_id", eventID, "error", err)
	}
}

func (s *Server) dispatch(w http.ResponseWriter, r *http.Request) {
	if s.opts.BeforeDispatch != nil {
		if err := s.opts.BeforeDispatch(r.Context()); err != nil {
			s.fail(w, err)
			return
		}
	}
	attempts, err := s.dispatcher.Drain(r.Context(), "", dispatchWindow)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"attempts": attempts})
}
