package security

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

type OTPCrypto struct{ master []byte }

func NewOTPCrypto(encoded string) (*OTPCrypto, error) {
	if encoded == "" {
		return nil, errors.New("OTP_ENCRYPTION_KEY is required")
	}
	key, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("OTP_ENCRYPTION_KEY must be base64: %w", err)
	}
	if len(key) < 32 {
		return nil, errors.New("OTP_ENCRYPTION_KEY must decode to at least 32 bytes")
	}
	return &OTPCrypto{master: append([]byte(nil), key...)}, nil
}

func (c *OTPCrypto) derive(purpose, tenantID string) []byte {
	h := hmac.New(sha256.New, c.master)
	_, _ = h.Write([]byte("atlas:otp:" + purpose + ":v1:" + tenantID))
	return h.Sum(nil)
}

func (c *OTPCrypto) Encrypt(tenantID, plaintext string) (string, error) {
	block, err := aes.NewCipher(c.derive("encryption", tenantID))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ciphertext := gcm.Seal(nil, nonce, []byte(plaintext), []byte("atlas:otp:v1:"+tenantID))
	return "v1." + base64.RawStdEncoding.EncodeToString(nonce) + "." + base64.RawStdEncoding.EncodeToString(ciphertext), nil
}

func (c *OTPCrypto) Decrypt(tenantID, envelope string) (string, error) {
	parts := strings.Split(envelope, ".")
	if len(parts) != 3 || parts[0] != "v1" {
		return "", errors.New("invalid otp encryption envelope")
	}
	nonce, err := base64.RawStdEncoding.DecodeString(parts[1])
	if err != nil {
		return "", errors.New("invalid otp encryption envelope")
	}
	ciphertext, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("invalid otp encryption envelope")
	}
	block, err := aes.NewCipher(c.derive("encryption", tenantID))
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(nonce) != gcm.NonceSize() {
		return "", errors.New("invalid otp encryption envelope")
	}
	plain, err := gcm.Open(nil, nonce, ciphertext, []byte("atlas:otp:v1:"+tenantID))
	if err != nil {
		return "", errors.New("invalid otp encryption envelope")
	}
	return string(plain), nil
}

func (c *OTPCrypto) Fingerprint(tenantID, identity string) []byte {
	h := hmac.New(sha256.New, c.derive("fingerprint", tenantID))
	_, _ = h.Write([]byte(identity))
	return h.Sum(nil)
}

func (c *OTPCrypto) CandidateID(tenantID, value string) string {
	h := hmac.New(sha256.New, c.derive("candidate", tenantID))
	_, _ = h.Write([]byte(value))
	return base64.RawURLEncoding.EncodeToString(h.Sum(nil))
}
