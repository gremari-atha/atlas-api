package portal_test

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/testnotipay"
)

type containerProvider struct {
	mu      sync.Mutex
	payment checkout.Payment
	creates int
	key     string
}

func (p *containerProvider) success() (checkout.Payment, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.payment.Status = "success"
	p.payment.StatusVersion = 2
	return p.payment, p.creates
}

// Listen only on this invocation's disposable bridge gateway. No public host
// port or live provider is used. The API validates this synthetic CA normally.
func newContainerProvider(t *testing.T, gateway, dir string) (string, string, *containerProvider) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "Synthetic local Notipay fixture"}, NotBefore: now.Add(-time.Minute), NotAfter: now.Add(time.Hour), IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}, IPAddresses: []net.IP{net.ParseIP(gateway)}}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	private, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certificate := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pair, err := tls.X509KeyPair(certificate, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: private}))
	if err != nil {
		t.Fatal(err)
	}
	ca := filepath.Join(dir, "synthetic-provider-ca.pem")
	if err := os.WriteFile(ca, certificate, 0644); err != nil {
		t.Fatal(err)
	}
	provider := &containerProvider{}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		provider.mu.Lock()
		defer provider.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.Header.Get("Authorization") != "Bearer synthetic" {
			w.WriteHeader(401)
			json.NewEncoder(w).Encode(map[string]any{"status_code": "401", "atlas": map[string]string{"error_code": "unauthenticated"}})
			return
		}
		if r.Method == "POST" && r.URL.Path == "/api/v1/transactions" {
			var request struct {
				Order     string `json:"order_id"`
				Reference string `json:"reference_id"`
				Amount    int64  `json:"amount"`
				Mode      string `json:"mode"`
				Merchant  string `json:"merchant_code"`
			}
			if json.NewDecoder(r.Body).Decode(&request) != nil || request.Amount != 7000 || request.Mode != "qris_payload" || request.Merchant != "fixture" {
				w.WriteHeader(400)
				return
			}
			provider.creates++
			if provider.key != "" && provider.key != r.Header.Get("Idempotency-Key") {
				w.WriteHeader(409)
				return
			}
			provider.key = r.Header.Get("Idempotency-Key")
			if provider.payment.ID == "" {
				created := time.Now().UTC()
				provider.payment = checkout.Payment{OrderID: request.Order, ID: "synthetic-container-payment", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic container merchant", Mode: "qris_payload", Reference: request.Reference, Amount: 7000, UniqueCode: 37, Total: 7037, QRISPayload: "SYNTHETIC-CONTAINER-NOT-PAYABLE", Status: "pending", StatusVersion: 1, CreatedAt: created, ExpiresAt: created.Add(2 * time.Minute), CheckingEndsAt: created.Add(3 * time.Minute)}
			}
		} else if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/synthetic-container-payment") {
			w.WriteHeader(404)
			return
		}
		json.NewEncoder(w).Encode(testnotipay.Representation(provider.payment))
	}))
	server.Listener.Close()
	server.Listener, err = net.Listen("tcp", net.JoinHostPort(gateway, "0"))
	if err != nil {
		t.Fatal(err)
	}
	server.TLS = &tls.Config{Certificates: []tls.Certificate{pair}}
	server.StartTLS()
	t.Cleanup(server.Close)
	return server.URL, ca, provider
}
