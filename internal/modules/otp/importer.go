package otp

import (
	"crypto/rand"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"

	"atlas-api/internal/protobuf/googleauth"
	"google.golang.org/protobuf/proto"
)

type decodedCandidate struct {
	Credential Credential
	Source     string
	Err        error
}

func decodeImports(payloads []string) ([]decodedCandidate, error) {
	if len(payloads) == 0 {
		return nil, errors.New("unsupported otp import")
	}
	google := make([]*googleauth.MigrationPayload, 0, len(payloads))
	for _, raw := range payloads {
		m, err := decodeGoogle(raw)
		if err != nil {
			google = nil
			break
		}
		google = append(google, m)
	}
	if google != nil {
		return googleCandidates(google)
	}
	var out []decodedCandidate
	for _, raw := range payloads {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		var candidates []decodedCandidate
		var matched bool
		var err error
		for _, adapter := range []func([]byte) ([]decodedCandidate, bool, error){decode2FAuth, decodeAegis, decode2FAS, decodeBitwarden} {
			candidates, matched, err = adapter([]byte(raw))
			if matched {
				break
			}
		}
		if matched {
			if err != nil {
				return nil, err
			}
			out = append(out, candidates...)
			continue
		}
		if strings.HasPrefix(raw, "{") || strings.HasPrefix(raw, "[") {
			return nil, errors.New("unsupported otp import")
		}
		for _, line := range strings.Split(raw, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			c, e := ParseURI(line)
			out = append(out, decodedCandidate{c, "otpauth_text", e})
		}
	}
	if len(out) == 0 {
		return nil, errors.New("unsupported otp import")
	}
	if len(out) > 10 {
		return nil, errors.New("otp import exceeds 10 candidates")
	}
	return out, nil
}

type twoFAuthExport struct {
	Services []struct {
		OTPType   string `json:"otp_type"`
		Name      string `json:"name"`
		Account   string `json:"account"`
		Issuer    string `json:"issuer"`
		Secret    string `json:"secret"`
		Algorithm string `json:"algorithm"`
		Digits    int    `json:"digits"`
		Period    int    `json:"period"`
		Counter   int64  `json:"counter"`
	} `json:"services"`
}

func decode2FAuth(b []byte) ([]decodedCandidate, bool, error) {
	var probe struct {
		Services []json.RawMessage `json:"services"`
	}
	if json.Unmarshal(b, &probe) != nil || len(probe.Services) == 0 {
		return nil, false, nil
	}
	var marker map[string]json.RawMessage
	if json.Unmarshal(probe.Services[0], &marker) != nil {
		return nil, false, nil
	}
	if _, ok := marker["otp_type"]; !ok {
		return nil, false, nil
	}
	var x twoFAuthExport
	if json.Unmarshal(b, &x) != nil {
		return nil, true, errors.New("unsupported otp import")
	}
	out := make([]decodedCandidate, 0, len(x.Services))
	for _, s := range x.Services {
		label := s.Name
		if s.Account != "" {
			label = s.Account
		}
		out = append(out, makeCandidate("2fauth", s.OTPType, label, s.Issuer, s.Secret, s.Algorithm, s.Digits, s.Period, s.Counter))
	}
	return out, true, nil
}

type aegisExport struct {
	Header struct {
		Slots json.RawMessage `json:"slots"`
	} `json:"header"`
	DB json.RawMessage `json:"db"`
}
type aegisDB struct {
	Entries []struct {
		Type   string `json:"type"`
		Name   string `json:"name"`
		Issuer string `json:"issuer"`
		Info   struct {
			Secret  string `json:"secret"`
			Algo    string `json:"algo"`
			Digits  int    `json:"digits"`
			Period  int    `json:"period"`
			Counter int64  `json:"counter"`
		} `json:"info"`
	} `json:"entries"`
}

func decodeAegis(b []byte) ([]decodedCandidate, bool, error) {
	var x aegisExport
	if json.Unmarshal(b, &x) != nil || x.DB == nil {
		return nil, false, nil
	}
	if len(x.Header.Slots) > 0 && string(x.Header.Slots) != "null" && string(x.Header.Slots) != "[]" {
		return nil, true, errors.New("encrypted otp import is unsupported")
	}
	if len(x.DB) > 0 && x.DB[0] == '"' {
		return nil, true, errors.New("encrypted otp import is unsupported")
	}
	var db aegisDB
	if json.Unmarshal(x.DB, &db) != nil {
		return nil, true, errors.New("unsupported otp import")
	}
	out := make([]decodedCandidate, 0, len(db.Entries))
	for _, e := range db.Entries {
		out = append(out, makeCandidate("aegis", e.Type, e.Name, e.Issuer, e.Info.Secret, e.Info.Algo, e.Info.Digits, e.Info.Period, e.Info.Counter))
	}
	return out, true, nil
}

type twoFASExport struct {
	Services []struct {
		Name   string `json:"name"`
		Secret string `json:"secret"`
		OTP    struct {
			Account   string `json:"account"`
			Issuer    string `json:"issuer"`
			Algorithm string `json:"algorithm"`
			Digits    int    `json:"digits"`
			Period    int    `json:"period"`
			Counter   int64  `json:"counter"`
			TokenType string `json:"tokenType"`
		} `json:"otp"`
	} `json:"services"`
	ServicesEncrypted json.RawMessage `json:"servicesEncrypted"`
}

func decode2FAS(b []byte) ([]decodedCandidate, bool, error) {
	var probe struct {
		Services          []json.RawMessage `json:"services"`
		ServicesEncrypted json.RawMessage   `json:"servicesEncrypted"`
	}
	if json.Unmarshal(b, &probe) != nil {
		return nil, false, nil
	}
	if len(probe.ServicesEncrypted) > 0 && string(probe.ServicesEncrypted) != "null" && string(probe.ServicesEncrypted) != "false" {
		return nil, true, errors.New("encrypted otp import is unsupported")
	}
	if len(probe.Services) == 0 {
		return nil, false, nil
	}
	var marker map[string]json.RawMessage
	_ = json.Unmarshal(probe.Services[0], &marker)
	if _, ok := marker["otp"]; !ok {
		return nil, false, nil
	}
	var x twoFASExport
	if json.Unmarshal(b, &x) != nil {
		return nil, true, errors.New("unsupported otp import")
	}
	out := make([]decodedCandidate, 0, len(x.Services))
	for _, s := range x.Services {
		label := s.Name
		if s.OTP.Account != "" {
			label = s.OTP.Account
		}
		out = append(out, makeCandidate("2fas", s.OTP.TokenType, label, s.OTP.Issuer, s.Secret, s.OTP.Algorithm, s.OTP.Digits, s.OTP.Period, s.OTP.Counter))
	}
	return out, true, nil
}

type bitwardenExport struct {
	Encrypted bool `json:"encrypted"`
	Items     []struct {
		Type  int    `json:"type"`
		Name  string `json:"name"`
		Login struct {
			Username string `json:"username"`
			TOTP     string `json:"totp"`
		} `json:"login"`
	} `json:"items"`
}

func decodeBitwarden(b []byte) ([]decodedCandidate, bool, error) {
	var probe map[string]json.RawMessage
	if json.Unmarshal(b, &probe) != nil {
		return nil, false, nil
	}
	if _, ok := probe["items"]; !ok {
		return nil, false, nil
	}
	var x bitwardenExport
	if json.Unmarshal(b, &x) != nil {
		return nil, true, errors.New("unsupported otp import")
	}
	if x.Encrypted {
		return nil, true, errors.New("encrypted otp import is unsupported")
	}
	var out []decodedCandidate
	for _, item := range x.Items {
		if item.Login.TOTP == "" {
			continue
		}
		if strings.HasPrefix(item.Login.TOTP, "otpauth://") {
			c, e := ParseURI(item.Login.TOTP)
			out = append(out, decodedCandidate{c, "bitwarden", e})
			continue
		}
		label := item.Login.Username
		if label == "" {
			label = item.Name
		}
		out = append(out, makeCandidate("bitwarden", "totp", label, item.Name, item.Login.TOTP, "sha1", 6, 30, 0))
	}
	return out, true, nil
}

func makeCandidate(source, typ, label, issuer, secret, algorithm string, digits, period int, counter int64) decodedCandidate {
	typ = strings.ToLower(typ)
	if typ == "" || typ == "token_type_totp" {
		typ = "totp"
	}
	if typ == "steam" {
		typ = "steamtotp"
	}
	if algorithm == "" {
		algorithm = "sha1"
	}
	if digits == 0 {
		digits = 6
	}
	c := Credential{Issuer: issuer, Label: label, Type: typ, Algorithm: strings.ToLower(algorithm), Digits: digits, Secret: secret}
	var err error
	c.Secret, err = NormalizeSecret(c.Secret)
	if err == nil {
		if typ == "hotp" {
			if counter < 0 {
				err = errors.New("invalid hotp parameters")
			} else {
				v := uint64(counter)
				c.Counter = &v
			}
		} else {
			if period == 0 {
				period = 30
			}
			c.Period = &period
		}
		if typ == "steamtotp" {
			c.Issuer = "Steam"
			c.Digits = 5
		}
		if err == nil {
			err = Validate(c)
		}
	}
	return decodedCandidate{c, source, err}
}

func decodeGoogle(raw string) (*googleauth.MigrationPayload, error) {
	u, e := url.Parse(strings.TrimSpace(raw))
	if e != nil || u.Scheme != "otpauth-migration" || u.Host != "offline" {
		return nil, errors.New("not google")
	}
	b, e := base64.StdEncoding.DecodeString(u.Query().Get("data"))
	if e != nil {
		b, e = base64.RawStdEncoding.DecodeString(u.Query().Get("data"))
	}
	if e != nil {
		return nil, e
	}
	m := &googleauth.MigrationPayload{}
	if e = proto.Unmarshal(b, m); e != nil {
		return nil, e
	}
	return m, nil
}
func googleCandidates(ms []*googleauth.MigrationPayload) ([]decodedCandidate, error) {
	if len(ms) == 0 {
		return nil, errors.New("invalid google authenticator batch")
	}
	size, id := ms[0].BatchSize, ms[0].BatchId
	if size < 1 || int(size) != len(ms) {
		return nil, errors.New("invalid google authenticator batch")
	}
	seen := map[int32]bool{}
	var out []decodedCandidate
	for _, m := range ms {
		if m.BatchId != id || m.BatchSize != size || m.BatchIndex < 0 || m.BatchIndex >= size || seen[m.BatchIndex] {
			return nil, errors.New("invalid google authenticator batch")
		}
		seen[m.BatchIndex] = true
		for _, p := range m.OtpParameters {
			alg, ok := map[int32]string{1: "sha1", 2: "sha256", 3: "sha512", 4: "md5"}[int32(p.Algorithm)]
			if !ok {
				return nil, errors.New("invalid google authenticator batch")
			}
			digits, ok := map[int32]int{1: 6, 2: 8}[int32(p.Digits)]
			if !ok {
				return nil, errors.New("invalid google authenticator batch")
			}
			sec := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(p.Secret)
			c := Credential{Issuer: p.Issuer, Label: p.Name, Algorithm: alg, Digits: digits, Secret: sec}
			switch int32(p.Type) {
			case 1:
				if p.Counter < 0 {
					return nil, errors.New("invalid google authenticator batch")
				}
				c.Type = "hotp"
				v := uint64(p.Counter)
				c.Counter = &v
			case 2:
				c.Type = "totp"
				q := 30
				c.Period = &q
			default:
				return nil, errors.New("invalid google authenticator batch")
			}
			out = append(out, decodedCandidate{c, "google_authenticator", Validate(c)})
		}
	}
	if len(out) > 10 {
		return nil, errors.New("otp import exceeds 10 candidates")
	}
	return out, nil
}

func googleExport(cs []Credential) ([]string, error) {
	for _, c := range cs {
		if c.Type == "steamtotp" {
			return nil, errors.New("steam is unsupported by google authenticator export")
		}
		if c.Type == "hotp" && *c.Counter > math.MaxInt64 {
			return nil, errors.New("hotp counter is unsupported by google authenticator export")
		}
	}
	const chunk = 5
	size := (len(cs) + chunk - 1) / chunk
	var raw [4]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return nil, err
	}
	batchID := int32(binary.BigEndian.Uint32(raw[:]) & math.MaxInt32)
	if batchID == 0 {
		batchID = 1
	}
	out := make([]string, 0, size)
	for i := 0; i < size; i++ {
		m := &googleauth.MigrationPayload{Version: 1, BatchSize: int32(size), BatchIndex: int32(i), BatchId: batchID}
		for _, c := range cs[i*chunk : min(len(cs), (i+1)*chunk)] {
			sec, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(c.Secret)
			p := &googleauth.OTPParameters{Secret: sec, Name: c.Label, Issuer: c.Issuer, Algorithm: googleauth.Algorithm(map[string]int32{"sha1": 1, "sha256": 2, "sha512": 3, "md5": 4}[c.Algorithm]), Digits: googleauth.DigitCount(map[int]int32{6: 1, 8: 2}[c.Digits]), Type: googleauth.OTPType_TOTP}
			if c.Type == "hotp" {
				p.Type = googleauth.OTPType_HOTP
				p.Counter = int64(*c.Counter)
			}
			if p.Digits == googleauth.DigitCount_DIGIT_COUNT_UNSPECIFIED {
				return nil, fmt.Errorf("google authenticator supports 6 or 8 digits")
			}
			m.OtpParameters = append(m.OtpParameters, p)
		}
		encoded, err := proto.Marshal(m)
		if err != nil {
			return nil, err
		}
		data := base64.StdEncoding.EncodeToString(encoded)
		out = append(out, "otpauth-migration://offline?data="+url.QueryEscape(data))
	}
	return out, nil
}
