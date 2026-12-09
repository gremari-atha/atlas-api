// Package testnotipay produces synthetic v2 wire fixtures for integration tests.
// It is not used by application code. Independent literal/actual producer tests
// are additionally required: this convenience mapper is not contract authority.
package testnotipay

import (
	"fmt"
	"strings"
	"time"

	"atlas-api/internal/modules/checkout"
)

// Order matches Atlas's documented server-generated order for a fixture reference.
func Order(reference string) string {
	parts := strings.Split(reference, ":")
	return "atlas-portal-" + strings.ReplaceAll(parts[len(parts)-1], "-", "")
}

func Representation(p checkout.Payment) map[string]any {
	return map[string]any{
		"status_code": "200", "status_message": "Synthetic fixture",
		"transaction_id": p.ID, "order_id": p.OrderID,
		"gross_amount": fmt.Sprintf("%d.00", p.Total), "currency": "IDR", "payment_type": "qris",
		"transaction_status": map[string]string{"pending": "pending", "verifying": "pending", "success": "settlement", "expired": "expire"}[p.Status],
		"qr_string":          p.QRISPayload,
		"atlas":              map[string]any{"kind": p.Kind, "merchant_code": p.MerchantCode, "merchant_name": p.MerchantName, "mode": p.Mode, "reference_id": p.Reference, "principal_amount": p.Amount, "unique_code": p.UniqueCode, "service_fee": 0, "rate_percent": "0", "status": p.Status, "status_version": p.StatusVersion, "created_at": p.CreatedAt.UTC(), "expires_at": p.ExpiresAt.UTC(), "checking_ends_at": p.CheckingEndsAt.UTC()},
	}
}

func Event(id, kind string, at time.Time, p checkout.Payment) map[string]any {
	wire := Representation(p)
	wire["id"], wire["type"], wire["contract_version"], wire["occurred_at"] = id, kind, 2, at.UTC()
	return wire
}
