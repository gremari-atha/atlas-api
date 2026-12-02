// Package testenv guards integration tests from application databases.
package testenv

import (
	"net/url"
	"os"
	"strconv"
	"testing"
)

// DatabaseURL accepts only explicit disposable loopback databases. It never
// reads .env or DATABASE_URL; required gates fail rather than silently skip.
func DatabaseURL(t *testing.T) string {
	t.Helper()
	raw := os.Getenv("ATLAS_TEST_DATABASE_URL")
	if raw == "" {
		if os.Getenv("ATLAS_REQUIRE_INTEGRATION") == "1" {
			t.Fatal("ATLAS_TEST_DATABASE_URL is required")
		}
		t.Skip("set ATLAS_TEST_DATABASE_URL to run database integration tests")
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("invalid disposable database URL (redacted)")
	}
	port, _ := strconv.Atoi(u.Port())
	if (u.Scheme != "postgres" && u.Scheme != "postgresql") || u.Hostname() != "127.0.0.1" ||
		port < 1024 || port == 5432 || u.User.Username() != "portal_test" ||
		u.Path != "/atlas_portal_test" || u.RawQuery != "sslmode=disable" || u.Fragment != "" {
		t.Fatal("ATLAS_TEST_DATABASE_URL must target the disposable loopback test stack")
	}
	return raw
}
