package config

import (
	"encoding/base64"
	"maps"
	"strings"
	"testing"
)

func complete() map[string]string {
	return map[string]string{
		"DATABASE_URL":   "postgres://localhost/hookrelay",
		"ADMIN_API_KEY":  strings.Repeat("a", 32),
		"ENCRYPTION_KEY": base64.StdEncoding.EncodeToString(make([]byte, 32)),
	}
}

func load(env map[string]string) (Config, error) {
	return Load(func(name string) string { return env[name] })
}

func TestMissingSecretsStopTheStart(t *testing.T) {
	for _, appEnv := range []string{"production", "development"} {
		_, err := load(map[string]string{"APP_ENV": appEnv})
		if err == nil {
			t.Fatalf("%s: an empty environment was accepted", appEnv)
		}
		for _, name := range []string{"DATABASE_URL", "ADMIN_API_KEY", "ENCRYPTION_KEY"} {
			if !strings.Contains(err.Error(), name) {
				t.Errorf("%s: the error does not mention %s", appEnv, name)
			}
		}
	}
}

func TestDefaultsAreTheStrictOnes(t *testing.T) {
	c, err := load(complete())
	if err != nil {
		t.Fatal(err)
	}
	if c.Development || c.DemoEnabled || c.Mode != ModeWorker {
		t.Fatalf("unexpected defaults: %+v", c)
	}
}

func TestInvalidValues(t *testing.T) {
	for _, change := range []map[string]string{
		{"ADMIN_API_KEY": "short"},
		{"ENCRYPTION_KEY": base64.StdEncoding.EncodeToString(make([]byte, 12))},
		{"DISPATCH_MODE": "sometimes"},
		{"DISPATCH_MODE": "serverless"},
		{"VERCEL": "1"},
		{"CRON_SECRET": "short"},
		{"DISPATCH_WORKERS": "0"},
		{"DELIVERY_TIMEOUT": "5"},
		{"DEMO_ENABLED": "true"},
		{"DEMO_ENABLED": "true", "PUBLIC_URL": "http://example.com"},
	} {
		env := complete()
		maps.Copy(env, change)
		if _, err := load(env); err == nil {
			t.Errorf("%v was accepted", change)
		}
	}
}

func TestVercelSelectsServerlessMode(t *testing.T) {
	env := complete()
	maps.Copy(env, map[string]string{
		"VERCEL": "1", "VERCEL_PROJECT_PRODUCTION_URL": "relay.example.com",
		"CRON_SECRET": strings.Repeat("c", 32), "DEMO_ENABLED": "true",
	})
	c, err := load(env)
	if err != nil {
		t.Fatal(err)
	}
	if c.Mode != ModeServerless || c.PublicURL != "https://relay.example.com" {
		t.Fatalf("mode = %s, public url = %s", c.Mode, c.PublicURL)
	}
}
