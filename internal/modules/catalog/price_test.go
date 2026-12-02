package catalog_test

import (
	"atlas-api/internal/modules/catalog"
	"testing"
)

func TestPromoPriceUsesApprovedRupiahExamples(t *testing.T) {
	for _, tc := range []struct {
		name           string
		base           int64
		kind           string
		discount, want int64
	}{
		{"no promo", 7000, "", 0, 7000}, {"percent rounds down to hundred", 7000, "percent", 15, 5900},
		{"nominal subtraction", 7000, "nominal", 2000, 5000}, {"replacement not subtraction", 7000, "price", 2000, 2000},
		{"percent exact hundred", 10000, "percent", 1, 9900}, {"maximum principal", 10000000, "", 0, 10000000},
		{"discount high base to payable", 20000000, "percent", 75, 5000000},
		{"replace high base with payable", 20000000, "price", 2000, 2000},
		{"large nominal exact subtraction", 9223372036854775807, "nominal", 9223372036854775806, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := catalog.Price(tc.base, tc.kind, tc.discount)
			if err != nil || got != tc.want {
				t.Fatalf("got%d err%v want%d", got, err, tc.want)
			}
		})
	}
}

func TestPromoPriceRejectsInvalidOrUnpayableAmounts(t *testing.T) {
	for _, tc := range []struct {
		base     int64
		kind     string
		discount int64
	}{
		{0, "", 0}, {-1, "", 0}, {10000001, "", 0}, {9223372036854775807, "percent", 1},
		{7000, "percent", 0}, {7000, "percent", 100}, {7000, "percent", -1}, {1, "percent", 99},
		{7000, "nominal", 0}, {7000, "nominal", 7000}, {7000, "nominal", 8000}, {7000, "price", 0}, {7000, "price", 7001}, {7000, "unknown", 1},
	} {
		if _, err := catalog.Price(tc.base, tc.kind, tc.discount); err == nil {
			t.Fatalf("invalid price accepted: %+v", tc)
		}
	}
}
