package otp

import (
	"encoding/base32"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

func NormalizeSecret(secret string) (string, error) {
	secret = strings.Map(func(r rune) rune {
		if r < 128 && unicode.IsSpace(r) {
			return -1
		}
		return unicode.ToUpper(r)
	}, strings.TrimSpace(secret))
	secret = strings.TrimRight(secret, "=")
	if secret == "" {
		return "", errors.New("invalid otp secret")
	}
	if _, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret); err != nil {
		return "", errors.New("invalid otp secret")
	}
	return secret, nil
}

func ParseURI(raw string) (Credential, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Scheme != "otpauth" {
		return Credential{}, errors.New("invalid otp uri")
	}
	t := strings.ToLower(u.Host)
	if t == "steam" {
		t = "steamtotp"
	}
	label, err := url.PathUnescape(strings.TrimPrefix(u.EscapedPath(), "/"))
	if err != nil || strings.TrimSpace(label) == "" {
		return Credential{}, errors.New("invalid otp uri")
	}
	q := u.Query()
	secret, err := NormalizeSecret(q.Get("secret"))
	if err != nil {
		return Credential{}, err
	}
	c := Credential{Issuer: strings.TrimSpace(q.Get("issuer")), Label: strings.TrimSpace(label), Type: t, Algorithm: strings.ToLower(q.Get("algorithm")), Secret: secret}
	if strings.Contains(c.Label, ":") {
		p := strings.SplitN(c.Label, ":", 2)
		prefix, remainder := strings.TrimSpace(p[0]), strings.TrimSpace(p[1])
		if c.Issuer == "" {
			c.Issuer, c.Label = prefix, remainder
		} else if strings.EqualFold(prefix, c.Issuer) {
			c.Label = remainder
		}
	}
	if c.Algorithm == "" {
		c.Algorithm = "sha1"
	}
	if t == "steamtotp" {
		c.Issuer = "Steam"
		c.Digits = 5
		p := 30
		c.Period = &p
	} else {
		c.Digits = 6
		if q.Get("digits") != "" {
			c.Digits, err = strconv.Atoi(q.Get("digits"))
			if err != nil {
				return Credential{}, errors.New("invalid otp uri")
			}
		}
		if t == "hotp" {
			v := uint64(0)
			if q.Get("counter") != "" {
				v, err = strconv.ParseUint(q.Get("counter"), 10, 64)
				if err != nil {
					return Credential{}, errors.New("invalid otp uri")
				}
			}
			c.Counter = &v
		} else {
			p := 30
			if q.Get("period") != "" {
				p, err = strconv.Atoi(q.Get("period"))
				if err != nil {
					return Credential{}, errors.New("invalid otp uri")
				}
			}
			c.Period = &p
		}
	}
	if err := Validate(c); err != nil {
		return Credential{}, err
	}
	return c, nil
}

func Validate(c Credential) error {
	if strings.TrimSpace(c.Label) == "" {
		return errors.New("invalid otp uri")
	}
	if _, err := NormalizeSecret(c.Secret); err != nil {
		return err
	}
	if c.Type != "totp" && c.Type != "hotp" && c.Type != "steamtotp" {
		return errors.New("invalid otp type")
	}
	if c.Algorithm != "sha1" && c.Algorithm != "sha256" && c.Algorithm != "sha512" && c.Algorithm != "md5" {
		return errors.New("invalid otp algorithm")
	}
	if c.Digits < 5 || c.Digits > 10 {
		return errors.New("invalid otp digits")
	}
	if c.Type == "hotp" {
		if c.Counter == nil || c.Period != nil {
			return errors.New("invalid hotp parameters")
		}
	} else if c.Period == nil || *c.Period <= 0 || c.Counter != nil {
		return errors.New("invalid totp parameters")
	}
	if c.Type == "steamtotp" && (c.Algorithm != "sha1" || c.Digits != 5) {
		return errors.New("invalid steam parameters")
	}
	return nil
}

func identity(c Credential) string {
	period := "null"
	if c.Period != nil {
		period = strconv.Itoa(*c.Period)
	}
	return fmt.Sprintf("%s\x00%s\x00%s\x00%d\x00%s", c.Type, c.Secret, c.Algorithm, c.Digits, period)
}
