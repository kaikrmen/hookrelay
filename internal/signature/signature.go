// Package signature implements the symmetric scheme of the Standard Webhooks
// specification (https://www.standardwebhooks.com): HMAC-SHA256 over
// "id.timestamp.body", sent in three webhook-* headers.
package signature

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	HeaderID        = "Webhook-Id"
	HeaderTimestamp = "Webhook-Timestamp"
	HeaderSignature = "Webhook-Signature"

	// Tolerance bounds how old, or how far in the future, a signed request may be.
	Tolerance = 5 * time.Minute

	secretPrefix  = "whsec_"
	versionPrefix = "v1,"
	maxSignatures = 5
)

var (
	ErrMalformed = errors.New("missing or malformed signature headers")
	ErrExpired   = errors.New("timestamp outside the tolerance window")
	ErrMismatch  = errors.New("signature does not match")
)

// The id must not contain a dot. With one, ("a", 1, "2.x") and ("a.1", 2, "x")
// would produce the same signed string.
var validID = regexp.MustCompile(`^[A-Za-z0-9_:-]{1,128}$`)

// NewSecret returns 32 random bytes in the "whsec_" text form.
func NewSecret() string {
	key := make([]byte, 32)
	_, _ = rand.Read(key) // crypto/rand.Read never returns an error
	return secretPrefix + base64.StdEncoding.EncodeToString(key)
}

// Sign sets the three headers for one outgoing request.
func Sign(h http.Header, secret, id string, at time.Time, body []byte) error {
	timestamp := strconv.FormatInt(at.Unix(), 10)
	mac, err := digest(secret, id, timestamp, body)
	if err != nil {
		return err
	}
	h.Set(HeaderID, id)
	h.Set(HeaderTimestamp, timestamp)
	h.Set(HeaderSignature, versionPrefix+base64.StdEncoding.EncodeToString(mac))
	return nil
}

// Envelope is the signature metadata of a request, not yet verified.
type Envelope struct {
	ID         string
	timestamp  string
	signatures []string
}

// Parse runs the checks that need no secret, so that garbage and old requests
// are rejected before the database is touched.
func Parse(h http.Header, now time.Time) (Envelope, error) {
	e := Envelope{
		ID:         h.Get(HeaderID),
		timestamp:  h.Get(HeaderTimestamp),
		signatures: strings.Fields(h.Get(HeaderSignature)),
	}
	seconds, err := strconv.ParseInt(e.timestamp, 10, 64)
	if err != nil || !validID.MatchString(e.ID) || len(e.signatures) == 0 || len(e.signatures) > maxSignatures {
		return Envelope{}, ErrMalformed
	}
	if age := now.Sub(time.Unix(seconds, 0)); age > Tolerance || age < -Tolerance {
		return Envelope{}, ErrExpired
	}
	return e, nil
}

// Verify accepts the request if any of its signatures is valid. Senders use
// several during a key rotation.
func (e Envelope) Verify(secret string, body []byte) error {
	want, err := digest(secret, e.ID, e.timestamp, body)
	if err != nil {
		return err
	}
	for _, s := range e.signatures {
		encoded, ok := strings.CutPrefix(s, versionPrefix)
		if !ok {
			continue
		}
		got, err := base64.StdEncoding.DecodeString(encoded)
		if err == nil && hmac.Equal(got, want) {
			return nil
		}
	}
	return ErrMismatch
}

func digest(secret, id, timestamp string, body []byte) ([]byte, error) {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, secretPrefix))
	if err != nil || len(key) == 0 {
		return nil, errors.New("signing secret is not valid base64")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(id + "." + timestamp + "."))
	mac.Write(body)
	return mac.Sum(nil), nil
}
