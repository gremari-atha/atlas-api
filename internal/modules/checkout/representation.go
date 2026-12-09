package checkout

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// decodeRepresentation is the only external payment decoder. Payment itself is
// an internal, allowlisted snapshot, not the provider's wire format.
func decodeRepresentation(raw []byte) (Payment, error) {
	var root map[string]json.RawMessage
	if !utf8.Valid(raw) || json.Unmarshal(raw, &root) != nil || root == nil {
		return Payment{}, ErrProviderUnknown
	}
	for _, old := range []string{"data", "payment"} {
		if _, exists := root[old]; exists {
			return Payment{}, ErrProviderUnknown
		}
	}
	if !requiredFields(root, "status_code", "transaction_id", "order_id", "gross_amount", "currency", "payment_type", "transaction_status", "qr_string", "atlas") {
		return Payment{}, ErrProviderUnknown
	}
	var wire struct {
		Code     string `json:"status_code"`
		ID       string `json:"transaction_id"`
		Order    string `json:"order_id"`
		Gross    string `json:"gross_amount"`
		Currency string `json:"currency"`
		Type     string `json:"payment_type"`
		Status   string `json:"transaction_status"`
		QR       string `json:"qr_string"`
		Atlas    struct {
			Kind      string `json:"kind"`
			Merchant  string `json:"merchant_code"`
			Name      string `json:"merchant_name"`
			Mode      string `json:"mode"`
			Reference string `json:"reference_id"`
			Principal int64  `json:"principal_amount"`
			Unique    int64  `json:"unique_code"`
			Status    string `json:"status"`
			Version   int64  `json:"status_version"`
			Created   string `json:"created_at"`
			Expires   string `json:"expires_at"`
			Checking  string `json:"checking_ends_at"`
		} `json:"atlas"`
	}
	var extension map[string]json.RawMessage
	if json.Unmarshal(raw, &wire) != nil || json.Unmarshal(root["atlas"], &extension) != nil || !requiredFields(extension, "kind", "merchant_code", "mode", "reference_id", "principal_amount", "unique_code", "status", "status_version", "created_at", "expires_at", "checking_ends_at") {
		return Payment{}, ErrProviderUnknown
	}
	if (wire.Code != "200" && wire.Code != "201") || wire.Currency != "IDR" || wire.Type != "qris" || !validOrder(wire.Order) || !strings.HasSuffix(wire.Gross, ".00") {
		return Payment{}, ErrProviderUnknown
	}
	integer := strings.TrimSuffix(wire.Gross, ".00")
	if integer == "" || len(integer) > 8 {
		return Payment{}, ErrProviderUnknown
	}
	for _, c := range integer {
		if c < '0' || c > '9' {
			return Payment{}, ErrProviderUnknown
		}
	}
	total, err := strconv.ParseInt(integer, 10, 64)
	if err != nil || strconv.FormatInt(total, 10) != integer {
		return Payment{}, ErrProviderUnknown
	}
	want := map[string]string{"pending": "pending", "verifying": "pending", "success": "settlement", "expired": "expire"}
	if want[wire.Atlas.Status] != wire.Status || wire.Status == "" {
		return Payment{}, ErrProviderUnknown
	}
	parseUTC := func(s string) (time.Time, error) {
		if !strings.HasSuffix(s, "Z") {
			return time.Time{}, ErrProviderUnknown
		}
		return time.Parse(time.RFC3339Nano, s)
	}
	created, e1 := parseUTC(wire.Atlas.Created)
	expires, e2 := parseUTC(wire.Atlas.Expires)
	checking, e3 := parseUTC(wire.Atlas.Checking)
	if e1 != nil || e2 != nil || e3 != nil {
		return Payment{}, ErrProviderUnknown
	}
	p := Payment{ID: wire.ID, OrderID: wire.Order, Kind: wire.Atlas.Kind, MerchantCode: wire.Atlas.Merchant, MerchantName: wire.Atlas.Name, Mode: wire.Atlas.Mode, Reference: wire.Atlas.Reference, Amount: wire.Atlas.Principal, UniqueCode: wire.Atlas.Unique, Total: total, QRISPayload: wire.QR, Status: wire.Atlas.Status, StatusVersion: wire.Atlas.Version, CreatedAt: created, ExpiresAt: expires, CheckingEndsAt: checking}
	if !validPayment(p) {
		return Payment{}, ErrProviderUnknown
	}
	return p, nil
}

func requiredFields(fields map[string]json.RawMessage, names ...string) bool {
	for _, name := range names {
		value, exists := fields[name]
		if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return false
		}
	}
	return true
}

func validOrder(s string) bool {
	if len(s) < 1 || len(s) > 50 {
		return false
	}
	for _, c := range s {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune("-_.~", c)) {
			return false
		}
	}
	return true
}
