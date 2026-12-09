// Package checkout owns public purchase intents and server-only payment I/O.
package checkout

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Payment struct {
	ID             string    `json:"id"`
	OrderID        string    `json:"order_id"`
	Kind           string    `json:"kind"`
	MerchantCode   string    `json:"merchant_code"`
	MerchantName   string    `json:"merchant_name"`
	Mode           string    `json:"mode"`
	Reference      string    `json:"reference_id"`
	Amount         int64     `json:"amount"`
	UniqueCode     int64     `json:"unique_code"`
	Total          int64     `json:"total"`
	QRISPayload    string    `json:"qris_payload"`
	Status         string    `json:"status"`
	StatusVersion  int64     `json:"status_version"`
	CreatedAt      time.Time `json:"created_at"`
	ExpiresAt      time.Time `json:"expires_at"`
	CheckingEndsAt time.Time `json:"checking_ends_at"`
}

// UnmarshalJSON rejects absent/null required values rather than turning a
// missing unique_code into a valid zero. Unknown private provider fields are
// intentionally ignored and never retained in our normalized payment snapshot.
func (p *Payment) UnmarshalJSON(raw []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return err
	}
	for _, name := range []string{"id", "order_id", "kind", "merchant_code", "mode", "reference_id", "amount", "unique_code", "total", "status", "status_version", "created_at", "expires_at", "checking_ends_at"} {
		value, exists := fields[name]
		if !exists || bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errors.New("invalid payment snapshot")
		}
	}
	type plain Payment
	var value plain
	if err := json.Unmarshal(raw, &value); err != nil {
		return err
	}
	*p = Payment(value)
	return nil
}

var ErrProviderUnknown = errors.New("payment result unknown")

// ProviderRejection proves only that this HTTP attempt was rejected. It does
// NOT prove absence after an earlier ambiguous attempt with the same key;
// durable checkout creation_unknown must retain its reservation in that case.
type ProviderRejection struct{ Code string }

func (e *ProviderRejection) Error() string { return "payment request rejected: " + e.Code }

// ProviderConflict fences all later creates for this saved intent. Only an
// authenticated exact-order/ID read may resolve it; it never proves absence.
type ProviderConflict struct{ Code string }

func (e *ProviderConflict) Error() string { return "payment integrity conflict: " + e.Code }

type Notipay struct {
	origin string
	client *http.Client
}

// NewNotipay accepts operator-owned HTTPS origin only, never a tenant URL.
// A transport can be injected for synthetic TLS tests; production nil uses
// certificate validation, bounded dial/TLS/header/total timeouts and no proxy.
func NewNotipay(origin string, transport http.RoundTripper) (*Notipay, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(origin, "#") || u.Opaque != "" {
		return nil, errors.New("Notipay requires exact HTTPS origin")
	}
	if port := u.Port(); port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, errors.New("invalid Notipay origin port")
		}
	}
	if transport == nil {
		transport = &http.Transport{DialContext: (&net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}).DialContext, TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}, TLSHandshakeTimeout: 5 * time.Second, ResponseHeaderTimeout: 8 * time.Second, IdleConnTimeout: 90 * time.Second, MaxIdleConns: 20, MaxIdleConnsPerHost: 10}
	}
	return &Notipay{origin: origin, client: &http.Client{Transport: transport, Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}, nil
}

func (n *Notipay) Create(ctx context.Context, key, idempotencyKey string, savedBody []byte) (Payment, error) {
	if key == "" || idempotencyKey == "" || len(idempotencyKey) > 128 || len(savedBody) == 0 || len(savedBody) > 16<<10 {
		return Payment{}, errors.New("invalid payment intent")
	}
	var expected struct {
		OrderID      string `json:"order_id"`
		MerchantCode string `json:"merchant_code"`
		Amount       int64  `json:"amount"`
		Mode         string `json:"mode"`
		Reference    string `json:"reference_id"`
	}
	if json.Unmarshal(savedBody, &expected) != nil || !validOrder(expected.OrderID) || expected.Amount < 1 || expected.Amount > 10000000 || expected.Mode != "qris_payload" || expected.MerchantCode == "" || expected.Reference == "" {
		return Payment{}, errors.New("invalid payment intent")
	}
	payment, err := n.request(ctx, http.MethodPost, "/api/v1/transactions", key, idempotencyKey, savedBody)
	if err != nil {
		return Payment{}, err
	}
	if payment.OrderID != expected.OrderID || payment.MerchantCode != expected.MerchantCode || payment.Amount != expected.Amount || payment.Mode != expected.Mode || payment.Reference != expected.Reference {
		return Payment{}, ErrProviderUnknown
	}
	return payment, nil
}

func (n *Notipay) Read(ctx context.Context, key, id string) (Payment, error) {
	if key == "" || id == "" || len(id) > 128 || strings.ContainsAny(id, "/\\?#\x00\r\n") {
		return Payment{}, errors.New("invalid payment identity")
	}
	payment, err := n.request(ctx, http.MethodGet, "/api/v1/transactions/"+url.PathEscape(id), key, "", nil)
	if err == nil && payment.ID != id {
		return Payment{}, ErrProviderUnknown
	}
	return payment, err
}

func (n *Notipay) ReadOrder(ctx context.Context, key, order string) (Payment, error) {
	if key == "" || !validOrder(order) {
		return Payment{}, errors.New("invalid payment order")
	}
	p, err := n.request(ctx, http.MethodGet, "/api/v1/orders/"+url.PathEscape(order)+"/status", key, "", nil)
	if err == nil && p.OrderID != order {
		return Payment{}, ErrProviderUnknown
	}
	return p, err
}

func (n *Notipay) request(ctx context.Context, method, path, key, intent string, body []byte) (Payment, error) {
	req, err := http.NewRequestWithContext(ctx, method, n.origin+path, bytes.NewReader(body))
	if err != nil {
		return Payment{}, ErrProviderUnknown
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Accept", "application/json")
	if method == http.MethodPost {
		// A transport-level replay after a possible commit could return an auth
		// rejection and conceal the earlier ambiguous result. Only Processor may
		// retry create, after persisting the generation, with the exact saved key.
		req.GetBody = nil
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", intent)
	}
	res, err := n.client.Do(req)
	if err != nil {
		return Payment{}, ErrProviderUnknown
	}
	defer res.Body.Close()
	media, _, err := mime.ParseMediaType(res.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return Payment{}, ErrProviderUnknown
	}
	raw, err := io.ReadAll(io.LimitReader(res.Body, 128<<10+1))
	if err != nil || len(raw) > 128<<10 {
		return Payment{}, ErrProviderUnknown
	}
	if res.StatusCode != 200 && res.StatusCode != 201 {
		var problem struct {
			StatusCode string `json:"status_code"`
			Atlas      struct {
				Code string `json:"error_code"`
			} `json:"atlas"`
		}
		if json.Unmarshal(raw, &problem) != nil || problem.StatusCode != strconv.Itoa(res.StatusCode) {
			return Payment{}, ErrProviderUnknown
		}
		if res.StatusCode == 409 && (problem.Atlas.Code == "idempotency_conflict" || problem.Atlas.Code == "order_id_conflict") {
			return Payment{}, &ProviderConflict{Code: problem.Atlas.Code}
		}
		allowed := false
		switch res.StatusCode {
		case 400:
			allowed = problem.Atlas.Code == "validation_error"
		case 401:
			allowed = problem.Atlas.Code == "unauthenticated"
		case 403:
			switch problem.Atlas.Code {
			case "account_frozen", "email_unverified", "onboarding_incomplete", "payments_blocked":
				allowed = true
			}
		case 404:
			allowed = problem.Atlas.Code == "not_found"
		case 409:
			switch problem.Atlas.Code {
			case "insufficient_credit", "merchant_not_ready", "amount_unavailable":
				allowed = true
			}
		}
		if method == http.MethodPost && allowed {
			return Payment{}, &ProviderRejection{Code: problem.Atlas.Code}
		}
		return Payment{}, ErrProviderUnknown
	}
	return decodeRepresentation(raw)
}

func validPayment(p Payment) bool {
	if p.ID == "" || len(p.ID) > 128 || strings.ContainsAny(p.ID, "/\\?#\x00\r\n") || !validOrder(p.OrderID) || p.Kind != "payment" || p.MerchantCode == "" || p.Mode != "qris_payload" || p.Reference == "" || p.Amount < 1 || p.Amount > 10000000 || p.UniqueCode < 0 || p.UniqueCode > 10000000 || p.Total < 1 || p.Total > 10000000 || p.Total != p.Amount+p.UniqueCode || p.StatusVersion < 1 {
		return false
	}
	if p.CreatedAt.IsZero() || !p.ExpiresAt.After(p.CreatedAt) || p.CheckingEndsAt.Before(p.ExpiresAt) || len(p.QRISPayload) > 16<<10 {
		return false
	}
	switch p.Status {
	case "pending":
		return p.QRISPayload != ""
	case "verifying", "success", "expired":
		return true
	default:
		return false
	}
}
