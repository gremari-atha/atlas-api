package security

import (
	"encoding/base64"
	"strings"
	"testing"
)

func testCrypto(t *testing.T) *OTPCrypto {
	t.Helper()
	c, err := NewOTPCrypto(base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32))))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestOTPCrypto(t *testing.T) {
	c := testCrypto(t)
	a, err := c.Encrypt("tenant-a", "SECRET")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := c.Encrypt("tenant-a", "SECRET")
	if a == b {
		t.Fatal("nonce was reused")
	}
	plain, err := c.Decrypt("tenant-a", a)
	if err != nil || plain != "SECRET" {
		t.Fatalf("roundtrip: %q %v", plain, err)
	}
	if _, err := c.Decrypt("tenant-b", a); err == nil {
		t.Fatal("cross-tenant decryption succeeded")
	}
	if _, err := c.Decrypt("tenant-a", "bad"); err == nil {
		t.Fatal("malformed envelope accepted")
	}
	if string(c.Fingerprint("tenant-a", "x")) == string(c.Fingerprint("tenant-b", "x")) {
		t.Fatal("fingerprints not tenant separated")
	}
}

func TestOTPCryptoInvalidKeys(t *testing.T) {
	for _, key := range []string{"", "not-base64", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := NewOTPCrypto(key); err == nil {
			t.Fatalf("accepted key %q", key)
		}
	}
}
