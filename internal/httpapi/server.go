// Package httpapi is the HTTP surface: ingestion, the dispatch trigger, the
// admin API, metrics and the public status page.
package httpapi

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"
	"uuid"

	"github.com/kaikrmen/hookrelay/internal/dispatch"
	"github.com/kaikrmen/hookrelay/internal/netguard"
	"github.com/kaikrmen/hookrelay/internal/store"
)

type Options struct {
	AdminAPIKey string
	CronSecret  string
	MaxAttempts int
	// PublicURL is the address for links that have to be absolute, such as the
	// canonical one. The page leaves them out when it is empty.
	PublicURL string
	// AttemptOnIngest makes the first delivery attempt part of the ingest
	// request, for platforms without background work.
	AttemptOnIngest bool
	// BeforeDispatch runs at the start of each dispatch call. The demo uses it to
	// add fresh traffic where no process stays up to do so.
	BeforeDispatch func(context.Context) error
}

type Server struct {
	store      *store.Store
	dispatcher *dispatch.Dispatcher
	guard      netguard.Guard
	log        *slog.Logger
	opts       Options
}

func New(s *store.Store, d *dispatch.Dispatcher, guard netguard.Guard, log *slog.Logger, opts Options) *Server {
	return &Server{store: s, dispatcher: d, guard: guard, log: log, opts: opts}
}

// Handler returns the routes. Extra routes (the demo receiver) share the same
// middleware.
func (s *Server) Handler(extra map[string]http.Handler) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.statusPage)
	mux.HandleFunc("GET /assets/{name}", s.asset)
	mux.HandleFunc("GET /robots.txt", s.robots)
	mux.HandleFunc("GET /sitemap.xml", s.sitemap)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("POST /v1/sources/{source}/events", s.ingest)

	admin := func(pattern string, h http.HandlerFunc) {
		mux.Handle(pattern, requireBearer(s.opts.AdminAPIKey, h))
	}
	admin("GET /metrics", s.metrics)
	admin("POST /v1/admin/sources", s.createSource)
	admin("GET /v1/admin/destinations", s.listDestinations)
	admin("POST /v1/admin/destinations", s.createDestination)
	admin("DELETE /v1/admin/destinations/{id}", s.deleteDestination)
	admin("GET /v1/admin/deliveries", s.listDeliveries)
	admin("POST /v1/admin/deliveries/{id}/replay", s.replay)

	if s.opts.CronSecret != "" {
		h := requireBearer(s.opts.CronSecret, http.HandlerFunc(s.dispatch))
		mux.Handle("POST /v1/dispatch", h)
		mux.Handle("GET /v1/dispatch", h) // Vercel Cron only sends GET
	}
	for pattern, h := range extra {
		mux.Handle(pattern, h)
	}
	return s.observe(mux)
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		s.log.Error("readiness check failed", "error", err)
		writeError(w, http.StatusServiceUnavailable, "database is not reachable")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

// observe adds security headers, a request id and one log line per request.
// Headers and query strings are never logged, because they can hold secrets.
func (s *Server) observe(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := uuid.New().String()
		h := w.Header()
		h.Set("X-Request-Id", id)
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; img-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")

		rec := &recorder{ResponseWriter: w, status: http.StatusOK}
		started := time.Now()
		next.ServeHTTP(rec, r)
		s.log.Info("request", "request_id", id, "method", r.Method, "path", r.URL.Path,
			"status", rec.status, "duration_ms", time.Since(started).Milliseconds())
	})
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	r.status = status
	r.ResponseWriter.WriteHeader(status)
}

// requireBearer compares digests, so the comparison time depends neither on the
// content nor on the length of the token.
func requireBearer(secret string, next http.Handler) http.Handler {
	want := sha256.Sum256([]byte(secret))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(token))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			writeError(w, http.StatusUnauthorized, "missing or wrong bearer token")
			return
		}
		next.ServeHTTP(w, r)
	})
}

var validName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

// fail maps store errors to responses. Unexpected ones are logged and hidden.
func (s *Server) fail(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeError(w, http.StatusNotFound, "not found")
	case errors.Is(err, store.ErrExists):
		writeError(w, http.StatusConflict, "already exists")
	case errors.Is(err, store.ErrPayloadConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		s.log.Error("request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal error")
	}
}
