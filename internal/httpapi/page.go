package httpapi

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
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
}).Option("missingkey=error").ParseFS(web, "web/*.html"))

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
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	fmt.Fprint(w, `<?xml version="1.0" encoding="UTF-8"?>
<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:xhtml="http://www.w3.org/1999/xhtml">
`)
	var alternates strings.Builder
	for _, language := range languages {
		fmt.Fprintf(&alternates, `<xhtml:link rel="alternate" hreflang="%s" href="%s"/>`,
			language, html.EscapeString(pageAddress(s.opts.PublicURL, language)))
	}
	for _, language := range languages {
		fmt.Fprintf(w, "<url><loc>%s</loc>%s</url>\n",
			html.EscapeString(pageAddress(s.opts.PublicURL, language)), alternates.String())
	}
	fmt.Fprintln(w, "</urlset>")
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
	language, asked := chooseLanguage(r)
	t := pageTexts[language]
	var page bytes.Buffer
	err = pageTemplate.ExecuteTemplate(&page, "page.html", map[string]any{
		"Language":  language,
		"T":         t.T,
		"Messages":  t.Messages,
		"Address":   pageAddress(s.opts.PublicURL, language),
		"Events":    groupByEvent(list, history, t),
		"Desks":     demo.Receivers,
		"PublicURL": s.opts.PublicURL,
	})
	if err != nil {
		s.fail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Language", language)
	w.Header().Set("Vary", "Cookie")
	if asked {
		s.rememberLanguage(w, language)
	}
	_, _ = page.WriteTo(w)
}

type eventView struct {
	Name       string
	ReceivedAt time.Time
	Received   string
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
	Stamp    string `json:"-"`
	Summary  string `json:"-"`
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

func groupByEvent(list []store.Delivery, history map[string][]store.Attempt, t texts) []eventView {
	var events []eventView
	for i, d := range list {
		name := eventName(d.ExternalID, t)
		if i == 0 || d.EventID != list[i-1].EventID {
			at := d.ReceivedAt.UTC()
			month := strings.Fields(t.say("months"))[at.Month()-1]
			events = append(events, eventView{
				Name: name, ReceivedAt: at, Received: fmt.Sprintf("%d %s, %s UTC", at.Day(), month, at.Format("15:04")),
			})
		}
		last := &events[len(events)-1]
		last.Journeys = append(last.Journeys, journey{
			ID: d.ID, Event: name, Receiver: d.Destination, Desk: demo.Desk(d.Destination),
			Status: d.Status, Tries: tries(d, history[d.ID], t), Stamp: t.say("stamp_" + d.Status), Summary: summary(d, t),
		})
	}
	for _, e := range events {
		slices.SortFunc(e.Journeys, func(a, b journey) int { return a.Desk - b.Desk })
	}
	return events
}

// eventName translates the kind of a demo event. The demo adds the date to its
// event ids to make them unique, so only the first two words matter.
func eventName(externalID string, t texts) string {
	words := strings.Split(externalID, "-")
	kind := words[:min(2, len(words))]
	if name := t.say("event_" + strings.Join(kind, "_")); name != "" {
		return name
	}
	return strings.Join(kind, " ")
}

func summary(d store.Delivery, t texts) string {
	switch {
	case d.Status == store.StatusDelivered && d.Attempts == 1:
		return t.say("summary_first")
	case d.Status == store.StatusDelivered:
		return t.say("summary_later", d.Attempts)
	case d.Status == store.StatusDead:
		return t.say("summary_dead", d.Attempts)
	case d.Attempts == 0:
		return t.say("summary_new")
	}
	return t.say("summary_waiting", d.MaxAttempts-d.Attempts)
}

// tries merges the attempt counter with the history. An attempt can lack a record
// when its process was stopped, or when it is older than the history table.
func tries(d store.Delivery, recorded []store.Attempt, t texts) []try {
	byNumber := make(map[int]store.Attempt, len(recorded))
	for _, a := range recorded {
		byNumber[a.Number] = a
	}
	out := make([]try, d.Attempts)
	for i := range out {
		number := i + 1
		accepted := number == d.Attempts && d.Status == store.StatusDelivered
		out[i] = try{Number: number, Accepted: accepted, Result: t.say("result_unknown")}
		if accepted {
			out[i].Result = t.say("result_accepted", d.LastStatus)
		}
		a, ok := byNumber[number]
		if !ok {
			continue
		}
		switch {
		case accepted:
		case a.HTTPStatus > 0:
			out[i].Result = t.say("result_refused", a.HTTPStatus)
		default:
			out[i].Result = t.say("result_unreachable")
		}
		out[i].At = a.FinishedAt.UTC().Format("15:04:05")
		out[i].Took = t.say("took_instant")
		if a.DurationMS > 0 {
			out[i].Took = t.say("took", a.DurationMS)
		}
		if next, ok := byNumber[number+1]; ok {
			started := next.FinishedAt.Add(-time.Duration(next.DurationMS) * time.Millisecond)
			// The space does not break, so the number keeps its unit.
			out[i].Wait = fmt.Sprintf("%.1f\u00a0s", started.Sub(a.FinishedAt).Seconds())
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
