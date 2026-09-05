package otp

import (
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"atlas-api/internal/protobuf/googleauth"
	"google.golang.org/protobuf/proto"
)

func TestNormalizeSecret(t *testing.T) {
	a, e := NormalizeSecret(" jbsw y3dp ehpk3pxp==== ")
	if e != nil || a != "JBSWY3DPEHPK3PXP" {
		t.Fatalf("%q %v", a, e)
	}
	b, _ := NormalizeSecret("JBSWY3DPEHPK3PXP")
	if identity(Credential{Type: "totp", Secret: a, Algorithm: "sha1", Digits: 6, Period: intp(30)}) != identity(Credential{Type: "totp", Secret: b, Algorithm: "sha1", Digits: 6, Period: intp(30)}) {
		t.Fatal("canonical identities differ")
	}
}
func intp(v int) *int        { return &v }
func uintp(v uint64) *uint64 { return &v }

func TestHOTP4226Vectors(t *testing.T) {
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	want := []string{"755224", "287082", "359152", "969429", "338314", "254676", "287922", "162583", "399871", "520489"}
	for i, w := range want {
		c := Credential{Label: "x", Type: "hotp", Algorithm: "sha1", Digits: 6, Secret: secret, Counter: uintp(uint64(i))}
		got, e := Generate(c, time.Time{})
		if e != nil || got != w {
			t.Fatalf("counter %d: %s %v", i, got, e)
		}
	}
}

func TestTOTP6238Vectors(t *testing.T) {
	vectors := []struct {
		at   int64
		want string
	}{{59, "94287082"}, {1111111109, "07081804"}, {1111111111, "14050471"}, {1234567890, "89005924"}, {2000000000, "69279037"}, {20000000000, "65353130"}}
	secret := base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString([]byte("12345678901234567890"))
	for _, v := range vectors {
		c := Credential{Label: "x", Type: "totp", Algorithm: "sha1", Digits: 8, Secret: secret, Period: intp(30)}
		got, e := Generate(c, time.Unix(v.at, 0))
		if e != nil || got != v.want {
			t.Fatalf("at %d: %s %v", v.at, got, e)
		}
	}
}

func TestMD5GenerationIsBoundsSafe(t *testing.T) {
	c := Credential{Label: "md5", Type: "hotp", Algorithm: "md5", Digits: 6, Secret: "JBSWY3DPEHPK3PXP", Counter: uintp(0)}
	for counter := uint64(0); counter < 10000; counter++ {
		c.Counter = uintp(counter)
		code, err := Generate(c, time.Time{})
		if err != nil || len(code) != 6 {
			t.Fatalf("counter %d: %q %v", counter, code, err)
		}
	}
}

func TestParseSteamAndExport(t *testing.T) {
	c, e := ParseURI("otpauth://steam/Steam:example?secret=JBSWY3DPEHPK3PXP&issuer=steam")
	if e != nil || c.Type != "steamtotp" || c.Digits != 5 || c.Issuer != "Steam" || c.Label != "example" {
		t.Fatalf("%+v %v", c, e)
	}
	if got := ExportURI(c); got[:16] != "otpauth://steam/" {
		t.Fatal(got)
	}
	code, e := Generate(c, time.Unix(0, 0))
	if e != nil || len(code) != 5 {
		t.Fatalf("%q %v", code, e)
	}
}

func TestParseURINormalizesMatchingIssuerPrefix(t *testing.T) {
	tests := []struct {
		name   string
		uri    string
		issuer string
		label  string
	}{
		{"matching", "otpauth://totp/Netflix:user@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Netflix", "Netflix", "user@example.com"},
		{"case insensitive", "otpauth://totp/NETFLIX:user@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Netflix", "Netflix", "user@example.com"},
		{"issuer from label", "otpauth://totp/Netflix:user@example.com?secret=JBSWY3DPEHPK3PXP", "Netflix", "user@example.com"},
		{"non-matching", "otpauth://totp/Personal:user@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Netflix", "Netflix", "Personal:user@example.com"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			c, err := ParseURI(test.uri)
			if err != nil || c.Issuer != test.issuer || c.Label != test.label {
				t.Fatalf("%+v %v", c, err)
			}
		})
	}
}

func TestVisibleLabelDoesNotChangeIdentity(t *testing.T) {
	a, err := ParseURI("otpauth://totp/Netflix:user@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Netflix")
	if err != nil {
		t.Fatal(err)
	}
	b := a
	b.Label = "Netflix:user@example.com"
	if identity(a) != identity(b) {
		t.Fatal("visible label changed credential identity")
	}
}

func TestCreateOverridesAndAmbiguous(t *testing.T) {
	label := "override"
	digits := 8
	c, _, e := prepareCreate(CreateRequest{URI: "otpauth://totp/original?secret=JBSWY3DPEHPK3PXP", Label: &label, Digits: &digits})
	if e != nil || c.Label != "override" || c.Digits != 8 {
		t.Fatalf("%+v %v", c, e)
	}
	secret := "JBSWY3DPEHPK3PXP"
	_, _, e = prepareCreate(CreateRequest{URI: "otpauth://totp/x?secret=" + secret, Secret: secret})
	if e == nil || e.Error() != "ambiguous otp create payload" {
		t.Fatal(e)
	}
}

func TestOptionalNull(t *testing.T) {
	var p UpdateRequest
	if e := json.Unmarshal([]byte(`{"account_id":null,"label":"x"}`), &p); e != nil {
		t.Fatal(e)
	}
	if !p.AccountID.Set || !p.AccountID.Null || !p.Label.Set || p.Label.Value != "x" {
		t.Fatalf("%+v", p)
	}
}

func TestOptionalID(t *testing.T) {
	tests := []struct {
		name    string
		body    string
		set     bool
		null    bool
		value   int64
		wantErr bool
	}{
		{"absent", `{}`, false, false, 0, false},
		{"null", `{"account_id":null}`, true, true, 0, false},
		{"string", `{"account_id":"123"}`, true, false, 123, false},
		{"number", `{"account_id":123}`, true, false, 123, false},
		{"empty", `{"account_id":""}`, true, false, 0, true},
		{"text", `{"account_id":"abc"}`, true, false, 0, true},
		{"zero", `{"account_id":0}`, true, false, 0, true},
		{"negative", `{"account_id":-1}`, true, false, 0, true},
		{"decimal", `{"account_id":1.5}`, true, false, 0, true},
		{"boolean", `{"account_id":true}`, true, false, 0, true},
		{"overflow", `{"account_id":"9223372036854775808"}`, true, false, 0, true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var p UpdateRequest
			err := json.Unmarshal([]byte(test.body), &p)
			if (err != nil) != test.wantErr {
				t.Fatalf("error=%v", err)
			}
			if !test.wantErr && (p.AccountID.Set != test.set || p.AccountID.Null != test.null || p.AccountID.Value != test.value) {
				t.Fatalf("%+v", p.AccountID)
			}
		})
	}
}

func TestAccountInfoJSONPresentation(t *testing.T) {
	b, err := json.Marshal(AccountInfo{ID: 12, Label: "internal", Email: "atlas@example.com", ProductName: "Netflix", VariantName: "Premium"})
	if err != nil {
		t.Fatal(err)
	}
	var value map[string]any
	if err = json.Unmarshal(b, &value); err != nil {
		t.Fatal(err)
	}
	if value["id"] != "12" || value["email"] != "atlas@example.com" || value["product_name"] != "Netflix" || value["variant_name"] != "Premium" {
		t.Fatalf("%s", b)
	}
}

func TestDecodeRejectsTrailingJSON(t *testing.T) {
	r := httptest.NewRequest("POST", "/otp", strings.NewReader(`{"uri":"x"} {"uri":"y"}`))
	w := httptest.NewRecorder()
	var request PreviewRequest
	if decode(w, r, &request) || w.Code != 400 {
		t.Fatalf("accepted trailing JSON: status=%d request=%+v", w.Code, request)
	}
}

func TestJSONAndPlainImports(t *testing.T) {
	ds, err := decodeImports([]string{`{"items":[{"type":1,"name":"Example","login":{"username":"mail","totp":"JBSWY3DPEHPK3PXP"}}]}`})
	if err != nil || len(ds) != 1 || ds[0].Credential.Label != "mail" {
		t.Fatalf("%+v %v", ds, err)
	}
	ds, err = decodeImports([]string{"otpauth://hotp/test?secret=JBSWY3DPEHPK3PXP&counter=4"})
	if err != nil || len(ds) != 1 || *ds[0].Credential.Counter != 4 {
		t.Fatalf("%+v %v", ds, err)
	}
	ds, err = decodeImports([]string{`{"items":[{"type":1,"name":"Example","login":{"username":"mail","totp":"otpauth://totp/Example:mail?secret=JBSWY3DPEHPK3PXP&issuer=Example"}}]}`})
	if err != nil || len(ds) != 1 || ds[0].Credential.Label != "mail" || ds[0].Credential.Issuer != "Example" {
		t.Fatalf("%+v %v", ds, err)
	}
}

func TestVendorImportFixtures(t *testing.T) {
	fixtures := []struct{ name, source, payload string }{
		{"2fauth", "2fauth", `{"services":[{"otp_type":"totp","name":"mail","issuer":"Example","secret":"JBSWY3DPEHPK3PXP","algorithm":"sha1","digits":6,"period":30}]}`},
		{"aegis", "aegis", `{"header":{"slots":null},"db":{"entries":[{"type":"totp","name":"mail","issuer":"Example","info":{"secret":"JBSWY3DPEHPK3PXP","algo":"sha1","digits":6,"period":30}}]}}`},
		{"2fas", "2fas", `{"services":[{"name":"Example","secret":"JBSWY3DPEHPK3PXP","otp":{"account":"mail","issuer":"Example","algorithm":"sha1","digits":6,"period":30,"tokenType":"totp"}}]}`},
		{"bitwarden", "bitwarden", `{"encrypted":false,"items":[{"type":1,"name":"Example","login":{"username":"mail","totp":"JBSWY3DPEHPK3PXP"}}]}`},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			ds, err := decodeImports([]string{fixture.payload})
			if err != nil || len(ds) != 1 || ds[0].Source != fixture.source || ds[0].Credential.Label != "mail" {
				t.Fatalf("%+v %v", ds, err)
			}
		})
	}
}

func TestEncryptedVendorFixtures(t *testing.T) {
	fixtures := []string{`{"header":{"slots":[{"type":1}]},"db":"ciphertext"}`, `{"servicesEncrypted":"ciphertext","services":[]}`, `{"encrypted":true,"items":[]}`}
	for _, fixture := range fixtures {
		if _, err := decodeImports([]string{fixture}); err == nil || err.Error() != "encrypted otp import is unsupported" {
			t.Fatalf("%s: %v", fixture, err)
		}
	}
}

func TestGeneratedProtobufIndependentWireFixture(t *testing.T) {
	wire, err := hex.DecodeString("0a110a036162631201781a0179200128013002100118012807")
	if err != nil {
		t.Fatal(err)
	}
	m := &googleauth.MigrationPayload{}
	if err = proto.Unmarshal(wire, m); err != nil {
		t.Fatal(err)
	}
	if len(m.OtpParameters) != 1 || string(m.OtpParameters[0].Secret) != "abc" || m.BatchId != 7 || m.OtpParameters[0].Type != googleauth.OTPType_TOTP {
		t.Fatalf("%+v", m)
	}
}

func TestGoogleRejectsUnknownTypeAndNegativeCounter(t *testing.T) {
	base := &googleauth.MigrationPayload{Version: 1, BatchSize: 1, BatchId: 1}
	for _, p := range []*googleauth.OTPParameters{{Secret: []byte("secret"), Name: "x", Algorithm: googleauth.Algorithm_SHA1, Digits: googleauth.DigitCount_SIX, Type: googleauth.OTPType_OTP_TYPE_UNSPECIFIED}, {Secret: []byte("secret"), Name: "x", Algorithm: googleauth.Algorithm_SHA1, Digits: googleauth.DigitCount_SIX, Type: googleauth.OTPType_HOTP, Counter: -1}} {
		base.OtpParameters = []*googleauth.OTPParameters{p}
		if _, err := googleCandidates([]*googleauth.MigrationPayload{base}); err == nil {
			t.Fatal("invalid google candidate accepted")
		}
	}
}

func TestGoogleBatchIDIsRandomNonzero(t *testing.T) {
	c := Credential{Label: "x", Type: "totp", Algorithm: "sha1", Digits: 6, Secret: "JBSWY3DPEHPK3PXP", Period: intp(30)}
	a, _ := googleExport([]Credential{c})
	b, _ := googleExport([]Credential{c})
	ma, _ := decodeGoogle(a[0])
	mb, _ := decodeGoogle(b[0])
	if ma.BatchId == 0 || mb.BatchId == 0 || ma.BatchId == mb.BatchId {
		t.Fatalf("batch ids: %d %d", ma.BatchId, mb.BatchId)
	}
}

func TestGoogleExportRoundTripAndSteamRejection(t *testing.T) {
	cs := []Credential{{Label: "one", Issuer: "Example", Type: "totp", Algorithm: "sha1", Digits: 6, Secret: "JBSWY3DPEHPK3PXP", Period: intp(30)}, {Label: "two", Type: "hotp", Algorithm: "sha256", Digits: 8, Secret: "JBSWY3DPEHPK3PXP", Counter: uintp(7)}}
	payloads, err := googleExport(cs)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := decodeImports(payloads)
	if err != nil || len(ds) != 2 || ds[1].Credential.Type != "hotp" || *ds[1].Credential.Counter != 7 {
		t.Fatalf("%+v %v", ds, err)
	}
	steam := Credential{Label: "steam", Type: "steamtotp", Algorithm: "sha1", Digits: 5, Secret: "JBSWY3DPEHPK3PXP", Period: intp(30)}
	if _, err := googleExport([]Credential{steam}); err == nil {
		t.Fatal("steam google export accepted")
	}
}

func TestImportLimit(t *testing.T) {
	lines := make([]string, 11)
	for i := range lines {
		lines[i] = "otpauth://totp/item?secret=JBSWY3DPEHPK3PXP"
	}
	if _, err := decodeImports([]string{strings.Join(lines, "\n")}); err == nil || err.Error() != "otp import exceeds 10 candidates" {
		t.Fatal(err)
	}
}
