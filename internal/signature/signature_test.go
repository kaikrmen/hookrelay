package signature

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

const testSecret = "whsec_" + "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

func TestMatchesPublishedVector(t *testing.T) {
	h := http.Header{}
	at := time.Unix(1614265330, 0)
	if err := Sign(h, testSecret, "msg_p5jXN8AQM9LWM0D4loKWxJek", at, []byte(`{"test": 2432232314}`)); err != nil {
		t.Fatal(err)
	}
	if got, want := h.Get(HeaderSignature), "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Fatalf("signature = %s, want %s", got, want)
	}
}

func TestVerify(t *testing.T) {
	now := time.Now()
	body := []byte(`{"ok":true}`)
	cases := []struct {
		name   string
		change func(h http.Header, body *[]byte)
		want   error
	}{
		{"valid", func(http.Header, *[]byte) {}, nil},
		{"one valid among several", func(h http.Header, _ *[]byte) {
			h.Set(HeaderSignature, "v1,AAAA v2,xyz "+h.Get(HeaderSignature))
		}, nil},
		{"body changed", func(_ http.Header, b *[]byte) { *b = []byte(`{"ok":false}`) }, ErrMismatch},
		{"id changed", func(h http.Header, _ *[]byte) { h.Set(HeaderID, "evt_2") }, ErrMismatch},
		{"timestamp moved", func(h http.Header, _ *[]byte) {
			h.Set(HeaderTimestamp, strconv.FormatInt(now.Unix()+1, 10))
		}, ErrMismatch},
		{"unknown version only", func(h http.Header, _ *[]byte) {
			h.Set(HeaderSignature, "v2,"+strings.TrimPrefix(h.Get(HeaderSignature), "v1,"))
		}, ErrMismatch},
		{"no signature", func(h http.Header, _ *[]byte) { h.Del(HeaderSignature) }, ErrMalformed},
		{"dot in the id", func(h http.Header, _ *[]byte) { h.Set(HeaderID, "evt.1") }, ErrMalformed},
		{"text timestamp", func(h http.Header, _ *[]byte) { h.Set(HeaderTimestamp, "today") }, ErrMalformed},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, sent := http.Header{}, body
			if err := Sign(h, testSecret, "evt_1", now, body); err != nil {
				t.Fatal(err)
			}
			c.change(h, &sent)
			e, err := Parse(h, now)
			if err == nil {
				err = e.Verify(testSecret, sent)
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("error = %v, want %v", err, c.want)
			}
		})
	}
}

func TestToleranceWindow(t *testing.T) {
	now := time.Now()
	for offset, want := range map[time.Duration]error{
		-Tolerance + 2*time.Second: nil,
		Tolerance - 2*time.Second:  nil,
		-Tolerance - 2*time.Second: ErrExpired,
		Tolerance + 2*time.Second:  ErrExpired,
	} {
		h := http.Header{}
		if err := Sign(h, testSecret, "evt_1", now.Add(offset), nil); err != nil {
			t.Fatal(err)
		}
		if _, err := Parse(h, now); !errors.Is(err, want) {
			t.Errorf("offset %s: error = %v, want %v", offset, err, want)
		}
	}
}

func TestNewSecretsAreUsableAndDistinct(t *testing.T) {
	a, b := NewSecret(), NewSecret()
	if a == b {
		t.Fatal("two secrets are equal")
	}
	h := http.Header{}
	if err := Sign(h, a, "evt_1", time.Now(), nil); err != nil {
		t.Fatal(err)
	}
	e, err := Parse(h, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Verify(b, nil); !errors.Is(err, ErrMismatch) {
		t.Fatalf("a different secret was accepted: %v", err)
	}
}
