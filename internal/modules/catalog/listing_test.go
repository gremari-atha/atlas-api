package catalog

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func decodeListing(t *testing.T, body string) (Listing, error) {
	t.Helper()
	var value Listing
	if err := json.Unmarshal([]byte(body), &value); err != nil {
		t.Fatalf("decode listing: %v", err)
	}
	_, err := validate(&value)
	return value, err
}

func errorCode(err error) string {
	var problem *Error
	if errors.As(err, &problem) {
		return problem.Code
	}
	return ""
}

func TestListingLegacyPayloadDefaultsNewFields(t *testing.T) {
	value, err := decodeListing(t, `{"active":true,"rules":["One device"]}`)
	if err != nil {
		t.Fatal(err)
	}
	if value.AccessWindowMinutes != 10 || value.Tags == nil || len(value.Tags) != 0 || value.ProductMetadata == nil || len(value.ProductMetadata) != 0 {
		t.Fatalf("legacy defaults missing: %+v", value)
	}
}

func TestListingAccessWindowValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{"min", `{"access_window_minutes":1}`, ""},
		{"max", `{"access_window_minutes":1440}`, ""},
		{"explicit zero", `{"access_window_minutes":0}`, "invalid_access_window"},
		{"negative", `{"access_window_minutes":-1}`, "invalid_access_window"},
		{"too high", `{"access_window_minutes":1441}`, "invalid_access_window"},
		{"decimal", `{"access_window_minutes":30.5}`, "invalid_access_window"},
		{"string", `{"access_window_minutes":"30"}`, "invalid_access_window"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			value, err := decodeListing(t, tc.body)
			if errorCode(err) != tc.want {
				t.Fatalf("want error %q got %v", tc.want, err)
			}
			if tc.want == "" && value.AccessWindowMinutes == 0 {
				t.Fatal("valid duration not preserved")
			}
		})
	}
}

func TestListingMetadataAndTagValidation(t *testing.T) {
	metadata := make([]map[string]string, 0, 15)
	for i := 0; i < 15; i++ {
		metadata = append(metadata, map[string]string{"title": " Judul ", "metadata": " key "})
	}
	raw, _ := json.Marshal(map[string]any{"product_metadata": metadata, "tags": []string{" Paket ", "Lisensi", "Tim"}})
	value, err := decodeListing(t, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(value.ProductMetadata) != 15 || value.ProductMetadata[0].Title != "Judul" || value.ProductMetadata[0].Metadata != "key" {
		t.Fatalf("metadata not trimmed: %+v", value.ProductMetadata[0])
	}
	if strings.Join(value.Tags, "|") != "Paket|Lisensi|Tim" {
		t.Fatalf("tags not trimmed/ordered: %v", value.Tags)
	}

	tooMany := append(metadata, map[string]string{"title": "X", "metadata": "y"})
	raw, _ = json.Marshal(map[string]any{"product_metadata": tooMany})
	if _, err := decodeListing(t, string(raw)); errorCode(err) != "invalid_product_metadata" {
		t.Fatalf("16 metadata items: %v", err)
	}
	for _, body := range []string{
		`{"product_metadata":[{"title":"","metadata":"pin"}]}`,
		`{"product_metadata":[{"title":"PIN","metadata":"   "}]}`,
		`{"product_metadata":[{"title":"` + strings.Repeat("x", 501) + `","metadata":"pin"}]}`,
		`{"product_metadata":[{"title":"PIN","metadata":"` + strings.Repeat("x", 501) + `"}]}`,
	} {
		if _, err := decodeListing(t, body); errorCode(err) != "invalid_product_metadata" {
			t.Fatalf("invalid metadata accepted: %v", err)
		}
	}
	for _, body := range []string{
		`{"tags":["a","b","c","d"]}`,
		`{"tags":[""]}`,
		`{"tags":["   "]}`,
		`{"tags":["` + strings.Repeat("x", 25) + `"]}`,
	} {
		if _, err := decodeListing(t, body); errorCode(err) != "invalid_tag" {
			t.Fatalf("invalid tags accepted: %v", err)
		}
	}
}
