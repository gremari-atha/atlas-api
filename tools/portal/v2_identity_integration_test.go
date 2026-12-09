package portal_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestV2PreparePersistsOneOrderBeforeProviderIO(t *testing.T) {
	f := newCapacityFixture(t)
	_, _, intent := prepareCheckout(t, f, checkoutRedis(t))
	var body []byte
	if err := f.pool.QueryRow(context.Background(), `SELECT notipay_request FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&body); err != nil {
		t.Fatal(err)
	}
	var request struct {
		Order     string `json:"order_id"`
		Reference string `json:"reference_id"`
	}
	if json.Unmarshal(body, &request) != nil || request.Order != "atlas-portal-"+strings.ReplaceAll(intent.ID.String(), "-", "") {
		t.Fatal("order identity not durably saved before I/O")
	}
	if strings.Contains(string(body), `"AP`) || request.Reference == "" {
		t.Fatal("claim secret leaked or payment correlation missing")
	}
	var stored string
	if err := f.pool.QueryRow(context.Background(), `SELECT notipay_order_id FROM portal_http.portal_checkout WHERE id=$1`, intent.ID).Scan(&stored); err != nil || stored != request.Order {
		t.Fatal("stored order and body differ")
	}
}
