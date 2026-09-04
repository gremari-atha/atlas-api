package otp

import (
	"net/url"
	"strconv"
	"strings"
)

func ExportURI(c Credential) string {
	t := c.Type
	if t == "steamtotp" {
		t = "steam"
	}
	u := &url.URL{Scheme: "otpauth", Host: t, Path: c.Label}
	q := url.Values{"secret": {c.Secret}, "algorithm": {strings.ToUpper(c.Algorithm)}, "digits": {strconv.Itoa(c.Digits)}}
	if c.Issuer != "" {
		q.Set("issuer", c.Issuer)
	}
	if c.Type == "hotp" {
		q.Set("counter", strconv.FormatUint(*c.Counter, 10))
	} else {
		q.Set("period", strconv.Itoa(*c.Period))
	}
	u.RawQuery = q.Encode()
	return u.String()
}
