package httpapi

import (
	"bytes"
	"embed"
	"html/template"
	"net/http"
	"time"

	"github.com/kaikrmen/hookrelay/internal/demo"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const statusPageDeliveries = 24

//go:embed web
var web embed.FS

var statusTemplate = template.Must(template.ParseFS(web, "web/status.html"))

func stylesheet(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "public, max-age=3600")
	http.ServeFileFS(w, r, web, "web/status.css")
}

type eventView struct {
	ExternalID string
	ReceivedAt time.Time
	Lines      []lineView
}

type lineView struct {
	store.Delivery
	Lamps []string
}

// statusPage is public, so it only ever reads the demo source.
func (s *Server) statusPage(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.Deliveries(r.Context(), demo.Source, "", statusPageDeliveries)
	if err != nil {
		s.fail(w, err)
		return
	}
	var page bytes.Buffer
	if err := statusTemplate.Execute(&page, map[string]any{"Events": groupByEvent(list), "Now": time.Now().UTC()}); err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = page.WriteTo(w)
}

func groupByEvent(list []store.Delivery) []eventView {
	var events []eventView
	for i, d := range list {
		if i == 0 || d.EventID != list[i-1].EventID {
			events = append(events, eventView{ExternalID: d.ExternalID, ReceivedAt: d.ReceivedAt.UTC()})
		}
		last := &events[len(events)-1]
		last.Lines = append(last.Lines, lineView{Delivery: d, Lamps: lamps(d)})
	}
	return events
}

// lamps draws one lamp per allowed attempt: failed, delivered or still unused.
func lamps(d store.Delivery) []string {
	out := make([]string, d.MaxAttempts)
	for i := range out {
		switch {
		case i >= d.Attempts:
			out[i] = "unused"
		case i == d.Attempts-1 && d.Status == store.StatusDelivered:
			out[i] = "delivered"
		default:
			out[i] = "failed"
		}
	}
	return out
}
