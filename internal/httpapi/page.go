package httpapi

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/kaikrmen/hookrelay/internal/demo"
	"github.com/kaikrmen/hookrelay/internal/store"
)

const pageDeliveries = 12

//go:embed web
var web embed.FS

var pageTemplate = template.Must(template.New("").Funcs(template.FuncMap{
	"asset": func(name string) string { return "/assets/" + name + "?v=" + assetVersion },
	"pile":  pile,
}).ParseFS(web, "web/*.html"))

// assetVersion changes with the content of any asset, so browsers can keep them
// for good and still get new ones after a deployment.
var assetVersion = func() string {
	sum := sha256.New()
	names, _ := fs.Glob(web, "web/assets/*")
	for _, name := range names {
		content, _ := web.ReadFile(name)
		sum.Write(content)
	}
	return hex.EncodeToString(sum.Sum(nil))[:10]
}()

func (s *Server) asset(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	font := strings.HasSuffix(name, ".woff2")
	if font {
		w.Header().Set("Content-Type", "font/woff2") // not in every system's table
	}
	if font || r.URL.Query().Get("v") == assetVersion {
		w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=3600")
	}
	http.ServeFileFS(w, r, web, "web/assets/"+name)
}

func (s *Server) robots(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, "User-agent: *\nAllow: /$\nAllow: /assets/\nDisallow: /v1/\n")
	if s.opts.PublicURL != "" {
		fmt.Fprintf(w, "\nSitemap: %s/sitemap.xml\n", s.opts.PublicURL)
	}
}

func (s *Server) sitemap(w http.ResponseWriter, r *http.Request) {
	if s.opts.PublicURL == "" {
		http.NotFound(w, r)
		return
	}
	var location bytes.Buffer
	template.HTMLEscape(&location, []byte(s.opts.PublicURL+"/"))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9"><url><loc>%s</loc></url></urlset>
`, location.String())
}

// statusPage is public, so it only ever reads the demo source.
func (s *Server) statusPage(w http.ResponseWriter, r *http.Request) {
	list, err := s.store.Deliveries(r.Context(), demo.Source, "", pageDeliveries)
	if err != nil {
		s.fail(w, err)
		return
	}
	ids := make([]string, len(list))
	for i, d := range list {
		ids[i] = d.ID
	}
	history, err := s.store.Attempts(r.Context(), ids)
	if err != nil {
		s.fail(w, err)
		return
	}
	var page bytes.Buffer
	err = pageTemplate.ExecuteTemplate(&page, "page.html", map[string]any{
		"Events":    groupByEvent(list, history),
		"Desks":     demo.Receivers,
		"PublicURL": s.opts.PublicURL,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = page.WriteTo(w)
}

type eventView struct {
	Name       string
	ReceivedAt time.Time
	Journeys   []journey
}

// journey is one delivery as the page tells it: the slip shows it as a table, and
// the script replays it in the drawing.
type journey struct {
	ID       string `json:"-"`
	Event    string `json:"event"`
	Receiver string `json:"receiver"`
	Desk     int    `json:"desk"`
	Status   string `json:"status"`
	Tries    []try  `json:"tries"`
	Left     int    `json:"-"`
}

type try struct {
	Number   int    `json:"number"`
	Accepted bool   `json:"accepted"`
	Result   string `json:"result"`
	At       string `json:"at"`
	Took     string `json:"took"`
	Wait     string `json:"wait"`
}

// JSON is the journey for the script, as the value of a data attribute.
func (j journey) JSON() (string, error) {
	raw, err := json.Marshal(j)
	return string(raw), err
}

func (j journey) Summary() string {
	switch {
	case j.Status == store.StatusDelivered && len(j.Tries) == 1:
		return "delivered first time"
	case j.Status == store.StatusDelivered:
		return fmt.Sprintf("delivered on try %d", len(j.Tries))
	case j.Status == store.StatusDead:
		return fmt.Sprintf("gave up after %d", len(j.Tries))
	case len(j.Tries) == 0:
		return "just arrived"
	}
	return fmt.Sprintf("waiting, %d tries left", j.Left)
}

func groupByEvent(list []store.Delivery, history map[string][]store.Attempt) []eventView {
	var events []eventView
	for i, d := range list {
		name := eventName(d.ExternalID)
		if i == 0 || d.EventID != list[i-1].EventID {
			events = append(events, eventView{Name: name, ReceivedAt: d.ReceivedAt.UTC()})
		}
		last := &events[len(events)-1]
		last.Journeys = append(last.Journeys, journey{
			ID: d.ID, Event: name, Receiver: d.Destination, Desk: demo.Desk(d.Destination),
			Status: d.Status, Tries: tries(d, history[d.ID]), Left: d.MaxAttempts - d.Attempts,
		})
	}
	for _, e := range events {
		slices.SortFunc(e.Journeys, func(a, b journey) int { return a.Desk - b.Desk })
	}
	return events
}

// eventName drops the date that the demo adds to make its event ids unique.
func eventName(externalID string) string {
	words := strings.Split(externalID, "-")
	return strings.Join(words[:min(2, len(words))], " ")
}

// tries merges the attempt counter with the history. An attempt can lack a record
// when its process was stopped, or when it is older than the history table.
func tries(d store.Delivery, recorded []store.Attempt) []try {
	byNumber := make(map[int]store.Attempt, len(recorded))
	for _, a := range recorded {
		byNumber[a.Number] = a
	}
	out := make([]try, d.Attempts)
	for i := range out {
		number := i + 1
		accepted := number == d.Attempts && d.Status == store.StatusDelivered
		out[i] = try{Number: number, Accepted: accepted, Result: "failed, no details recorded"}
		if accepted {
			out[i].Result = fmt.Sprintf("accepted with %d", d.LastStatus)
		}
		a, ok := byNumber[number]
		if !ok {
			continue
		}
		if !accepted {
			out[i].Result = a.Error
		}
		out[i].At = a.FinishedAt.UTC().Format("15:04:05")
		out[i].Took = fmt.Sprintf("%d ms", a.DurationMS)
		if a.DurationMS == 0 {
			out[i].Took = "under 1 ms"
		}
		if next, ok := byNumber[number+1]; ok {
			started := next.FinishedAt.Add(-time.Duration(next.DurationMS) * time.Millisecond)
			out[i].Wait = fmt.Sprintf("%.1f s", started.Sub(a.FinishedAt).Seconds())
		}
	}
	return out
}

// pile places the capsules of a pigeonhole: a loose heap, three to a row.
func pile(i int) template.HTMLAttr {
	x, y := 42+(i%3)*62, 80-(i/3)*24
	tilt := []int{-4, 3, -2, 6, -5}[i%5]
	return template.HTMLAttr(fmt.Sprintf("translate(%d %d) rotate(%d)", x+(i/3)*18, y, tilt))
}
