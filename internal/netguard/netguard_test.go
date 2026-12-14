package netguard

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestAddressPolicy(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "::1", "0.0.0.0", "::",
		"10.1.2.3", "172.16.0.1", "192.168.1.1", "fd00::1",
		"169.254.169.254", "fe80::1", "fd00:ec2::254", // cloud metadata and link-local
		"100.64.0.1", "198.18.0.1", "224.0.0.1", "255.255.255.255", "ff02::1",
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", // IPv4 mapped in IPv6
		"64:ff9b::a9fe:a9fe", "2002:7f00:1::", "2001:0:7f00:1::", // IPv4 embedded in IPv6
	}
	allowed := []string{"1.1.1.1", "93.184.215.14", "2606:4700:4700::1111"}

	for _, s := range blocked {
		if err := (Guard{}).checkIP(netip.MustParseAddr(s)); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s was allowed", s)
		}
	}
	for _, s := range allowed {
		if err := (Guard{}).checkIP(netip.MustParseAddr(s)); err != nil {
			t.Errorf("%s was blocked", s)
		}
	}
}

func TestDevelopmentOnlyAddsLoopback(t *testing.T) {
	dev := Guard{AllowLocal: true}
	if err := dev.CheckURL("http://127.0.0.1:9000/hook"); err != nil {
		t.Errorf("loopback was rejected: %v", err)
	}
	for _, u := range []string{"http://169.254.169.254/latest/meta-data", "http://192.168.0.10/"} {
		if err := dev.CheckURL(u); !errors.Is(err, ErrBlocked) {
			t.Errorf("%s was allowed in development", u)
		}
	}
}

func TestCheckURL(t *testing.T) {
	for _, u := range []string{
		"http://example.com/hook", "ftp://example.com", "https://", "not a url", "//example.com",
		"https://user:pass@example.com/", "https://127.0.0.1/", "https://[::1]/", "file:///etc/passwd",
	} {
		if (Guard{}).CheckURL(u) == nil {
			t.Errorf("%q was accepted", u)
		}
	}
	if err := (Guard{}).CheckURL("https://example.com/hook?token=x"); err != nil {
		t.Errorf("a normal url was rejected: %v", err)
	}
}

// The name "localhost" passes CheckURL, as would any public name that resolves
// to an internal address. Only the check at dial time can stop it.
func TestDialTimeCheckStopsNamesThatResolveInside(t *testing.T) {
	reached := false
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer server.Close()
	target := strings.Replace(server.URL, "127.0.0.1", "localhost", 1)

	_, err := (Guard{}).Client(time.Second).Get(target)
	if !errors.Is(err, ErrBlocked) || reached {
		t.Fatalf("error = %v, reached = %v", err, reached)
	}
	if _, err := (Guard{AllowLocal: true}).Client(time.Second).Get(target); err != nil || !reached {
		t.Fatalf("development client: error = %v, reached = %v", err, reached)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			t.Error("the redirect was followed")
		}
		http.Redirect(w, r, "/internal", http.StatusTemporaryRedirect)
	}))
	defer server.Close()
	res, err := (Guard{AllowLocal: true}).Client(time.Second).Get(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusTemporaryRedirect {
		t.Fatalf("status = %d", res.StatusCode)
	}
}
