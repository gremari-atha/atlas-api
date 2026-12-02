package portal_test

import (
	"bytes"
	"encoding/base64"
	"testing"

	"atlas-api/internal/modules/portal"
)

func TestOperatorKeyAndOriginMustBeExplicit(t *testing.T) {
	t.Setenv("PORTAL_SECRETS_KEY_VERSION", "1")
	t.Setenv("PORTAL_SECRETS_PREVIOUS_KEYS", "")
	t.Setenv("PORTAL_BROWSER_MAX_AGE", "")
	t.Setenv("PORTAL_PUBLIC_ORIGIN", "https://portal.example.test")
	for _, key := range []string{"", "invalid", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 31))} {
		t.Setenv("PORTAL_SECRETS_KEY", key)
		if _, err := portal.OptionsFromEnv(); err == nil {
			t.Fatal("missing/invalid encryption key accepted")
		}
	}
	for _, origin := range []string{"", "http://portal.example", "https://portal.example/path", "https://portal.example?query=1", "https://user@portal.example"} {
		_, err := portal.NewHandler(nil, portal.Options{PublicOrigin: origin, CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
		if err == nil {
			t.Fatal("invalid public origin accepted")
		}
	}
	t.Setenv("PORTAL_SECRETS_KEY", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32)))
	for _, value := range []string{"1", "9999999999999", "invalid"} {
		t.Setenv("PORTAL_BROWSER_MAX_AGE", value)
		if _, err := portal.OptionsFromEnv(); err == nil {
			t.Fatal("invalid browser lifetime accepted")
		}
	}
}
