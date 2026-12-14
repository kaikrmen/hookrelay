package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/kaikrmen/hookrelay/internal/demo"
	"github.com/kaikrmen/hookrelay/internal/dispatch"
	"github.com/kaikrmen/hookrelay/internal/httpapi"
	"github.com/kaikrmen/hookrelay/internal/netguard"
	"github.com/kaikrmen/hookrelay/internal/signature"
	"github.com/kaikrmen/hookrelay/internal/store"
	"github.com/kaikrmen/hookrelay/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

const (
	adminKey = "admin-key-for-tests-admin-key-for-tests"
	cronKey  = "cron-key-for-tests-cron-key-for-tests-"
)

type relay struct {
	*testing.T
	url   string
	store *store.Store
	logs  *bytes.Buffer
}

// start runs the service in serverless mode, where a response already includes
// the first delivery attempt. That keeps the tests free of sleeps.
func start(t *testing.T) relay {
	t.Helper()
	s, _ := testdb.New(t)
	logs := &bytes.Buffer{}
	log := slog.New(slog.NewJSONHandler(logs, nil))
	guard := netguard.Guard{AllowLocal: true}
	dispatcher := dispatch.New(s, guard, log, dispatch.Options{Workers: 2, Timeout: time.Second, BaseDelay: 10 * time.Millisecond})

	mux := http.NewServeMux()
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	d := demo.New(s, server.URL, 4)
	api := httpapi.New(s, dispatcher, guard, log, httpapi.Options{
		AdminAPIKey: adminKey, CronSecret: cronKey, MaxAttempts: 4, PublicURL: "https://relay.example.com", AttemptOnIngest: true, BeforeDispatch: d.Seed,
	})
	mux.Handle("/", api.Handler(map[string]http.Handler{demo.ReceiverPath: http.HandlerFunc(d.Receiver)}))
	return relay{t, server.URL, s, logs}
}

func (r relay) call(method, path, token, body string) (int, map[string]any) {
	r.Helper()
	req, _ := http.NewRequest(method, r.url+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return r.do(req)
}

func (r relay) get(path string) (*http.Response, string) {
	r.Helper()
	res, err := http.Get(r.url + path)
	if err != nil {
		r.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func (r relay) do(req *http.Request) (int, map[string]any) {
	r.Helper()
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		r.Fatal(err)
	}
	defer res.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(res.Body).Decode(&out)
	return res.StatusCode, out
}

func (r relay) source(name string) string {
	r.Helper()
	status, body := r.call("POST", "/v1/admin/sources", adminKey, `{"name":"`+name+`"}`)
	if status != http.StatusCreated {
		r.Fatalf("create source: %d %v", status, body)
	}
	return body["secret"].(string)
}

func (r relay) signedEvent(source, secret, id string, at time.Time, body string) *http.Request {
	r.Helper()
	req, _ := http.NewRequest("POST", r.url+"/v1/sources/"+source+"/events", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	if err := signature.Sign(req.Header, secret, id, at, []byte(body)); err != nil {
		r.Fatal(err)
	}
	return req
}

func TestEventTravelsFromSourceToDestination(t *testing.T) {
	r := start(t)
	secret := r.source("shop")
	received := ""
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		received = string(b)
	}))
	defer target.Close()
	status, body := r.call("POST", "/v1/admin/destinations", adminKey, `{"source":"shop","name":"crm","url":"`+target.URL+`"}`)
	if status != http.StatusCreated || !strings.HasPrefix(body["secret"].(string), "whsec_") {
		t.Fatalf("create destination: %d %v", status, body)
	}

	payload := `{"type":"order.paid"}`
	status, body = r.do(r.signedEvent("shop", secret, "evt_1", time.Now(), payload))
	if status != http.StatusAccepted || body["deliveries"] != 1.0 || received != payload {
		t.Fatalf("ingest: %d %v, received %q", status, body, received)
	}
	received = ""
	status, body = r.do(r.signedEvent("shop", secret, "evt_1", time.Now(), payload))
	if status != http.StatusOK || body["duplicate"] != true || received != "" {
		t.Fatalf("replayed event: %d %v, received %q", status, body, received)
	}
	if status, _ = r.do(r.signedEvent("shop", secret, "evt_1", time.Now(), `{"type":"other"}`)); status != http.StatusConflict {
		t.Fatalf("same id with another payload: %d", status)
	}
}

func TestIngestRejections(t *testing.T) {
	r := start(t)
	secret := r.source("shop")
	now := time.Now()
	cases := []struct {
		name string
		req  *http.Request
		edit func(*http.Request)
		want int
	}{
		{"unsigned", r.signedEvent("shop", secret, "e", now, `{}`), func(q *http.Request) { q.Header.Del(signature.HeaderSignature) }, 401},
		{"wrong secret", r.signedEvent("shop", signature.NewSecret(), "e", now, `{}`), nil, 401},
		{"unknown source", r.signedEvent("nobody", secret, "e", now, `{}`), nil, 401},
		{"old timestamp", r.signedEvent("shop", secret, "e", now.Add(-6*time.Minute), `{}`), nil, 401},
		{"not JSON", r.signedEvent("shop", secret, "e", now, `{`), nil, 400},
		{"form content", r.signedEvent("shop", secret, "e", now, `{}`), func(q *http.Request) { q.Header.Set("Content-Type", "text/plain") }, 415},
		{"too large", r.signedEvent("shop", secret, "e", now, `"`+strings.Repeat("x", 256<<10)+`"`), nil, 413},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.edit != nil {
				c.edit(c.req)
			}
			if status, body := r.do(c.req); status != c.want {
				t.Fatalf("status = %d %v, want %d", status, body, c.want)
			}
		})
	}
	stats, err := r.store.Stats(context.Background())
	if err != nil || stats.EventCount != 0 {
		t.Fatalf("%d events were stored, error = %v", stats.EventCount, err)
	}
}

func TestProtectedRoutesNeedTheirOwnKey(t *testing.T) {
	r := start(t)
	routes := []struct{ method, path, wrong string }{
		{"GET", "/metrics", cronKey},
		{"POST", "/v1/admin/sources", cronKey},
		{"GET", "/v1/admin/destinations", cronKey},
		{"POST", "/v1/admin/destinations", cronKey},
		{"DELETE", "/v1/admin/destinations/x", cronKey},
		{"GET", "/v1/admin/deliveries", cronKey},
		{"POST", "/v1/admin/deliveries/x/replay", cronKey},
		{"GET", "/v1/dispatch", adminKey},
		{"POST", "/v1/dispatch", adminKey},
	}
	for _, route := range routes {
		for _, token := range []string{"", route.wrong} {
			if status, _ := r.call(route.method, route.path, token, ""); status != http.StatusUnauthorized {
				t.Errorf("%s %s with token %q: %d", route.method, route.path, token, status)
			}
		}
	}
}

func TestUnsafeDestinationsAreRefused(t *testing.T) {
	r := start(t)
	r.source("shop")
	for _, target := range []string{"http://169.254.169.254/latest", "https://10.0.0.1/", "ftp://example.com/", "https://u:p@example.com/"} {
		status, _ := r.call("POST", "/v1/admin/destinations", adminKey, `{"source":"shop","name":"x","url":"`+target+`"}`)
		if status != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d", target, status)
		}
	}
	if status, _ := r.call("POST", "/v1/admin/destinations", adminKey, `{"source":"none","name":"x","url":"https://example.com"}`); status != http.StatusNotFound {
		t.Errorf("unknown source: %d", status)
	}
}

func TestDemoShowsRetriesDeadLettersAndReplay(t *testing.T) {
	r := start(t)
	if status, body := r.call("GET", "/v1/dispatch", cronKey, ""); status != http.StatusOK || body["attempts"] != 24.0 {
		// Three events: 1 attempt to warehouse, 3 to crm-flaky and 4 to erp-offline each.
		t.Fatalf("dispatch: %d %v", status, body)
	}
	_, body := r.call("GET", "/v1/admin/deliveries?status=dead", adminKey, "")
	dead := body["deliveries"].([]any)
	if len(dead) != 3 || dead[0].(map[string]any)["destination"] != "erp-offline" {
		t.Fatalf("dead deliveries = %v", dead)
	}

	path := "/v1/admin/deliveries/" + dead[0].(map[string]any)["id"].(string) + "/replay"
	if status, _ := r.call("POST", path, adminKey, ""); status != http.StatusAccepted {
		t.Fatalf("replay: %d", status)
	}
	if status, _ := r.call("POST", path, adminKey, ""); status != http.StatusNotFound {
		t.Fatalf("replay of a pending delivery: %d", status)
	}
	if _, body := r.call("POST", "/v1/dispatch", cronKey, ""); body["attempts"] != 4.0 {
		t.Fatalf("attempts after the replay = %v", body["attempts"])
	}
	if status, _ := r.call("POST", "/demo/receivers/warehouse", "", `{}`); status != http.StatusUnauthorized {
		t.Fatalf("unsigned request to the demo receiver: %d", status)
	}
}

func TestStatusPageShowsOnlyTheDemo(t *testing.T) {
	r := start(t)
	r.source("private-customer")
	_, _ = r.store.CreateDestination(context.Background(), store.Destination{Source: "private-customer", Name: "undisclosed-desk", URL: "https://example.com"}, signature.NewSecret())
	_, _ = r.store.AddEvent(context.Background(), "private-customer", "secret-event", []byte(`{}`), 1)
	r.call("POST", "/v1/dispatch", cronKey, "")

	res, page := r.get("/")
	for _, part := range []string{
		"delivered first time", "delivered on try\u00a03", "gave up after\u00a04",
		"receiver answered 503", "&#34;number&#34;:3,&#34;accepted&#34;:true",
		`<link rel="canonical" href="https://relay.example.com/">`,
	} {
		if !strings.Contains(page, part) {
			t.Errorf("the page lacks %q", part)
		}
	}
	if strings.Contains(page, "secret-event") || strings.Contains(page, "undisclosed-desk") {
		t.Error("the page shows a private source")
	}
	policy := res.Header.Get("Content-Security-Policy")
	if !strings.HasPrefix(policy, "default-src 'none'; script-src 'self'; ") || strings.Contains(policy, "unsafe") {
		t.Errorf("content security policy = %q", policy)
	}
	if inline := regexp.MustCompile(`<script>|<style|\sstyle=|\son[a-z]+=`).FindString(page); inline != "" {
		t.Errorf("the page has inline code that the policy blocks: %s", inline)
	}
}

func TestAssetsOfThePage(t *testing.T) {
	r := start(t)
	_, page := r.get("/")
	links := regexp.MustCompile(`(?:href|src)="(/assets/[^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(links) < 5 {
		t.Fatalf("only %d assets in the page", len(links))
	}
	for _, link := range links {
		res, _ := r.get(link[1])
		if res.StatusCode != http.StatusOK || !strings.Contains(res.Header.Get("Cache-Control"), "immutable") {
			t.Errorf("%s: %d, cache %q", link[1], res.StatusCode, res.Header.Get("Cache-Control"))
		}
	}
	if res, _ := r.get("/assets/share.png"); res.Header.Get("Content-Type") != "image/png" {
		t.Errorf("share image: %d %s", res.StatusCode, res.Header.Get("Content-Type"))
	}
	for _, path := range []string{"/assets/", "/assets/none.css", "/assets/..%2Fpage.html", "/assets/%2e%2e%2fpage.html"} {
		if res, _ := r.get(path); res.StatusCode == http.StatusOK {
			t.Errorf("%s was served", path)
		}
	}
}

func TestLanguageOfThePage(t *testing.T) {
	r := start(t)
	r.call("POST", "/v1/dispatch", cronKey, "")
	cases := []struct{ name, query, cookie, want string }{
		{"first visit", "", "", "en"},
		{"asked for", "?lang=es", "", "es"},
		{"remembered", "", "es", "es"},
		{"asked for another", "?lang=en", "es", "en"},
		{"unknown", "?lang=xx", "yy", "en"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", r.url+"/"+c.query, nil)
			req.Header.Set("Accept-Language", "es-MX,es;q=0.9") // ignored on purpose
			if c.cookie != "" {
				req.AddCookie(&http.Cookie{Name: "lang", Value: c.cookie})
			}
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer res.Body.Close()
			raw, _ := io.ReadAll(res.Body)
			if page := string(raw); !strings.Contains(page, `<html lang="`+c.want+`">`) ||
				!strings.Contains(page, `hreflang="`+c.want+`" lang="`+c.want+`" aria-current="true"`) {
				t.Errorf("the page is not in %s", c.want)
			}
			chosen := c.query == "?lang="+c.want
			if got := len(res.Cookies()) == 1; got != chosen {
				t.Errorf("cookie set = %v, want %v", got, chosen)
			}
		})
	}

	_, page := r.get("/?lang=es")
	for _, part := range []string{
		"pedido pagado", "entregado a la primera", "el destinatario respondió 503",
		`<link rel="canonical" href="https://relay.example.com/?lang=es">`,
		`<link rel="alternate" hreflang="x-default" href="https://relay.example.com/">`,
	} {
		if !strings.Contains(page, part) {
			t.Errorf("the Spanish page lacks %q", part)
		}
	}
	if strings.Contains(page, "receiver answered") {
		t.Error("the Spanish page has an English result")
	}
}

func TestFilesForSearchEngines(t *testing.T) {
	r := start(t)
	if _, body := r.get("/robots.txt"); !strings.Contains(body, "Sitemap: https://relay.example.com/sitemap.xml") {
		t.Errorf("robots.txt = %q", body)
	}
	if res, body := r.get("/sitemap.xml"); !strings.HasPrefix(res.Header.Get("Content-Type"), "application/xml") ||
		!strings.Contains(body, "<loc>https://relay.example.com/</loc>") ||
		!strings.Contains(body, "<loc>https://relay.example.com/?lang=es</loc>") {
		t.Errorf("sitemap.xml = %q", body)
	}
}

func TestMetricsAndHealth(t *testing.T) {
	r := start(t)
	r.call("POST", "/v1/dispatch", cronKey, "")
	req, _ := http.NewRequest("GET", r.url+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+adminKey)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(res.Body)
	for _, line := range []string{
		`hookrelay_events 3`, `hookrelay_deliveries{status="delivered"} 6`, `hookrelay_deliveries{status="dead"} 3`,
		`hookrelay_attempts_total{outcome="retried"} 15`, `hookrelay_oldest_due_seconds 0.000`,
	} {
		if !strings.Contains(string(raw), line+"\n") {
			t.Errorf("missing metric: %s", line)
		}
	}
	for _, path := range []string{"/healthz", "/readyz"} {
		if status, _ := r.call("GET", path, "", ""); status != http.StatusOK {
			t.Errorf("%s: %d", path, status)
		}
	}
	r.store.Close()
	if status, _ := r.call("GET", "/readyz", "", ""); status != http.StatusServiceUnavailable {
		t.Errorf("readiness without a database: %d", status)
	}
	if status, _ := r.call("GET", "/healthz", "", ""); status != http.StatusOK {
		t.Errorf("liveness without a database: %d", status)
	}
}

func TestLogsHoldNoSecrets(t *testing.T) {
	r := start(t)
	secret := r.source("shop")
	req := r.signedEvent("shop", secret, "evt_1", time.Now(), `{"card":"4242"}`)
	signed := req.Header.Get(signature.HeaderSignature)
	r.do(req)
	r.call("GET", "/metrics?debug=in-the-query", adminKey, "")
	logs := r.logs.String()
	for _, private := range []string{secret, signed, adminKey, "4242", "in-the-query"} {
		if strings.Contains(logs, private) {
			t.Errorf("the logs contain %q", private)
		}
	}
	if !strings.Contains(logs, "/v1/sources/shop/events") {
		t.Error("the request was not logged")
	}
}
