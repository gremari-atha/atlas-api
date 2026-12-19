package portalaccess

import (
	"reflect"
	"testing"
)

func strPtr(value string) *string { return &value }

func TestResolveProfileMetadata(t *testing.T) {
	configured := []byte(`[
		{"title":"PIN","metadata":"pin"},
		{"title":"Kode","metadata":"code"},
		{"title":"Nomor","metadata":"number"},
		{"title":"Aktif","metadata":"active"},
		{"title":"Kosong","metadata":"empty"},
		{"title":"Hilang","metadata":"missing"},
		{"title":"Beda","metadata":"PIN"},
		{"title":"Objek","metadata":"object"},
		{"title":"Null","metadata":"null"}
	]`)
	raw := `{"pin":"0012","code":"  A B  ","number":1234,"active":true,"empty":"   ","object":{"x":1},"null":null,"extra":"secret"}`
	got := resolveProfileMetadata(configured, strPtr(raw))
	want := []ProfileMetadataEntry{
		{Title: "PIN", Value: "0012"},
		{Title: "Kode", Value: "  A B  "},
		{Title: "Nomor", Value: "1234"},
		{Title: "Aktif", Value: "true"},
		{Title: "Kosong", Value: "-"},
		{Title: "Hilang", Value: "-"},
		{Title: "Beda", Value: "-"},
		{Title: "Objek", Value: "-"},
		{Title: "Null", Value: "-"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("resolved metadata mismatch:\n got %#v\nwant %#v", got, want)
	}
}

func TestResolveProfileMetadataMissingOrInvalidRaw(t *testing.T) {
	configured := []byte(`[{"title":"PIN","metadata":"pin"}]`)
	for _, raw := range []*string{nil, strPtr(""), strPtr("not-json"), strPtr(`["pin"]`), strPtr(`null`)} {
		got := resolveProfileMetadata(configured, raw)
		if len(got) != 1 || got[0].Value != "-" {
			t.Fatalf("invalid raw should resolve missing: %#v", got)
		}
	}
	if got := resolveProfileMetadata([]byte(`[]`), strPtr(`{"pin":"1234"}`)); got == nil || len(got) != 0 {
		t.Fatalf("empty configuration must return non-nil empty slice: %#v", got)
	}
	if got := resolveProfileMetadata(nil, nil); got == nil || len(got) != 0 {
		t.Fatalf("nil configuration must return non-nil empty slice: %#v", got)
	}
}
