// Package config reads the process environment and refuses incomplete setups.
package config

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Mode selects which driver runs the dispatcher.
type Mode string

const (
	// ModeWorker keeps a pool of goroutines running for the life of the process.
	ModeWorker Mode = "worker"
	// ModeServerless only delivers while a request is open.
	ModeServerless Mode = "serverless"
)

const minSecretLength = 32

type Config struct {
	Port            string
	DatabaseURL     string
	Development     bool
	Mode            Mode
	AdminAPIKey     string
	CronSecret      string
	EncryptionKey   []byte
	PublicURL       string
	DemoEnabled     bool
	Workers         int
	MaxAttempts     int
	BaseDelay       time.Duration
	DeliveryTimeout time.Duration
}

// Load validates every variable and reports all problems at once. There are no
// fallback secrets: a missing one is an error in development too.
func Load(getenv func(string) string) (Config, error) {
	r := reader{getenv: getenv}
	onVercel := getenv("VERCEL") != ""

	defaultMode := ModeWorker
	if onVercel {
		defaultMode = ModeServerless
	}

	c := Config{
		Port:            r.text("PORT", "8080"),
		DatabaseURL:     r.required("DATABASE_URL"),
		Development:     r.text("APP_ENV", "production") == "development",
		Mode:            Mode(r.text("DISPATCH_MODE", string(defaultMode))),
		AdminAPIKey:     r.secret("ADMIN_API_KEY"),
		EncryptionKey:   r.key("ENCRYPTION_KEY"),
		DemoEnabled:     r.text("DEMO_ENABLED", "false") == "true",
		Workers:         r.integer("DISPATCH_WORKERS", 4, 1, 64),
		MaxAttempts:     r.integer("DELIVERY_MAX_ATTEMPTS", 10, 1, 50),
		BaseDelay:       r.duration("DELIVERY_BASE_DELAY", 10*time.Second, time.Millisecond, time.Hour),
		DeliveryTimeout: r.duration("DELIVERY_TIMEOUT", 5*time.Second, 100*time.Millisecond, 20*time.Second),
	}

	switch c.Mode {
	case ModeServerless:
		c.CronSecret = r.secret("CRON_SECRET")
	case ModeWorker:
		if getenv("CRON_SECRET") != "" {
			c.CronSecret = r.secret("CRON_SECRET")
		}
	default:
		r.fail("DISPATCH_MODE must be %q or %q", ModeWorker, ModeServerless)
	}

	if c.DemoEnabled {
		c.PublicURL = r.publicURL(c.Development, c.Port)
	}
	return c, errors.Join(r.problems...)
}

type reader struct {
	getenv   func(string) string
	problems []error
}

func (r *reader) fail(format string, args ...any) {
	r.problems = append(r.problems, fmt.Errorf(format, args...))
}

func (r *reader) text(name, fallback string) string {
	if v := r.getenv(name); v != "" {
		return v
	}
	return fallback
}

func (r *reader) required(name string) string {
	v := r.getenv(name)
	if v == "" {
		r.fail("%s is required", name)
	}
	return v
}

func (r *reader) secret(name string) string {
	v := r.required(name)
	if v != "" && len(v) < minSecretLength {
		r.fail("%s must have at least %d characters", name, minSecretLength)
	}
	return v
}

func (r *reader) key(name string) []byte {
	v := r.required(name)
	if v == "" {
		return nil
	}
	key, err := base64.StdEncoding.DecodeString(v)
	if err != nil || len(key) != 32 {
		r.fail("%s must be 32 random bytes in base64", name)
	}
	return key
}

func (r *reader) integer(name string, fallback, low, high int) int {
	v := r.getenv(name)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < low || n > high {
		r.fail("%s must be a number from %d to %d", name, low, high)
	}
	return n
}

func (r *reader) duration(name string, fallback, low, high time.Duration) time.Duration {
	v := r.getenv(name)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil || d < low || d > high {
		r.fail("%s must be a duration from %s to %s", name, low, high)
	}
	return d
}

// publicURL is where the demo destinations live: this same service, reached
// from the outside like any other receiver.
func (r *reader) publicURL(development bool, port string) string {
	raw := r.getenv("PUBLIC_URL")
	if raw == "" {
		if host := r.getenv("VERCEL_PROJECT_PRODUCTION_URL"); host != "" {
			raw = "https://" + host
		} else if development {
			raw = "http://localhost:" + port
		}
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && !development) {
		r.fail("PUBLIC_URL must be an https URL when DEMO_ENABLED is true")
	}
	return strings.TrimSuffix(raw, "/")
}
