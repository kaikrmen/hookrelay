package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"uuid"

	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const (
	maxAdminBytes    = 16 << 10
	defaultListLimit = 50
	maxListLimit     = 200
)

func (s *Server) createSource(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !validName.MatchString(in.Name) {
		writeError(w, http.StatusUnprocessableEntity, "name must be lowercase letters, digits and hyphens")
		return
	}
	secret := signature.NewSecret()
	if err := s.store.CreateSource(r.Context(), in.Name, secret); err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": in.Name, "secret": secret})
}

func (s *Server) createDestination(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Source string `json:"source"`
		Name   string `json:"name"`
		URL    string `json:"url"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if !validName.MatchString(in.Name) {
		writeError(w, http.StatusUnprocessableEntity, "name must be lowercase letters, digits and hyphens")
		return
	}
	if err := s.guard.CheckURL(in.URL); err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	secret := signature.NewSecret()
	d, err := s.store.CreateDestination(r.Context(), store.Destination{Source: in.Source, Name: in.Name, URL: in.URL}, secret)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, struct {
		store.Destination
		Secret string `json:"secret"`
	}{d, secret})
}

func (s *Server) listDestinations(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.Destinations(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"destinations": list})
}

func (s *Server) deleteDestination(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.store.DeleteDestination(r.Context(), id); err != nil {
		s.fail(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) listDeliveries(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	status := q.Get("status")
	switch status {
	case "", store.StatusPending, store.StatusDelivered, store.StatusDead:
	default:
		writeError(w, http.StatusBadRequest, "status must be pending, delivered or dead")
		return
	}
	limit := defaultListLimit
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > maxListLimit {
			writeError(w, http.StatusBadRequest, fmt.Sprintf("limit must be from 1 to %d", maxListLimit))
			return
		}
		limit = n
	}
	list, err := s.store.Deliveries(r.Context(), q.Get("source"), status, limit)
	if err != nil {
		s.fail(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"deliveries": list})
}

func (s *Server) replay(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if err := s.store.Replay(r.Context(), id, s.opts.MaxAttempts); err != nil {
		s.fail(w, err)
		return
	}
	s.dispatcher.Notify()
	writeJSON(w, http.StatusAccepted, map[string]string{"id": id, "status": store.StatusPending})
}

// metrics writes the Prometheus text format. Gauges come from the database and
// are the same on every instance; the attempt counter belongs to this process.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	stats, err := s.store.Stats(r.Context())
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	fmt.Fprintf(w, "# HELP hookrelay_events Stored events.\n# TYPE hookrelay_events gauge\nhookrelay_events %d\n", stats.EventCount)
	fmt.Fprint(w, "# HELP hookrelay_deliveries Deliveries by state.\n# TYPE hookrelay_deliveries gauge\n")
	for _, status := range []string{store.StatusPending, store.StatusDelivered, store.StatusDead} {
		fmt.Fprintf(w, "hookrelay_deliveries{status=%q} %d\n", status, stats.ByStatus[status])
	}
	fmt.Fprintf(w, "# HELP hookrelay_oldest_due_seconds How long the oldest due delivery has waited.\n"+
		"# TYPE hookrelay_oldest_due_seconds gauge\nhookrelay_oldest_due_seconds %.3f\n", stats.OldestDue.Seconds())
	counts := &s.dispatcher.Counts
	fmt.Fprintf(w, "# HELP hookrelay_attempts_total Attempts made by this process.\n# TYPE hookrelay_attempts_total counter\n"+
		"hookrelay_attempts_total{outcome=\"delivered\"} %d\n"+
		"hookrelay_attempts_total{outcome=\"retried\"} %d\n"+
		"hookrelay_attempts_total{outcome=\"dead\"} %d\n",
		counts.Delivered.Load(), counts.Retried.Load(), counts.Dead.Load())
}

func readJSON(w http.ResponseWriter, r *http.Request, into any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxAdminBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		writeError(w, http.StatusBadRequest, "body is not the expected JSON object")
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (string, bool) {
	id, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		writeError(w, http.StatusNotFound, "not found")
		return "", false
	}
	return id.String(), true
}
