package otp

import (
	"crypto/hmac"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"hash"
	"math"
	"time"

	pquernaotp "github.com/pquerna/otp"
)

const steamAlphabet = "23456789BCDFGHJKMNPQRTVWXY"

var _ = pquernaotp.AlgorithmSHA1

func Generate(c Credential, now time.Time) (string, error) {
	var counter uint64
	if c.Type == "hotp" {
		counter = *c.Counter
	} else {
		counter = uint64(now.Unix() / int64(*c.Period))
	}
	return generateCounter(c, counter)
}

func generateCounter(c Credential, counter uint64) (string, error) {
	secret, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(c.Secret)
	if err != nil {
		return "", err
	}
	var hf func() hash.Hash
	switch c.Algorithm {
	case "sha1":
		hf = sha1.New
	case "sha256":
		hf = sha256.New
	case "sha512":
		hf = sha512.New
	case "md5":
		hf = md5.New
	}
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, counter)
	d := hmac.New(hf, secret)
	_, _ = d.Write(b)
	sum := d.Sum(nil)
	maxOffset := len(sum) - 4
	off := int(sum[len(sum)-1] & 15)
	if off > maxOffset {
		off %= maxOffset + 1
	}
	n := (uint32(sum[off])&127)<<24 | uint32(sum[off+1])<<16 | uint32(sum[off+2])<<8 | uint32(sum[off+3])
	if c.Type == "steamtotp" {
		out := make([]byte, 5)
		for i := range out {
			out[i] = steamAlphabet[n%uint32(len(steamAlphabet))]
			n /= uint32(len(steamAlphabet))
		}
		return string(out), nil
	}
	return fmt.Sprintf("%0*d", c.Digits, uint64(n)%uint64(math.Pow10(c.Digits))), nil
}
