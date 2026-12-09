package portal_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/checkout"
	"atlas-api/internal/modules/portal"
	"atlas-api/internal/modules/transaction"
	"atlas-api/internal/testnotipay"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"sync/atomic"
)

func TestPortalSPAFailedAndUnknownRealBrowser(t *testing.T) {
	for _, mode := range []string{"failed", "unknown"} {
		t.Run(mode, func(t *testing.T) {
			f := newCapacityFixture(t)
			_, _, intent := paidCheckout(t, f)
			ctx := context.Background()
			if mode == "unknown" {
				if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.transaction_ts(id,customer,platform,total_price) SELECT ap_id,'Synthetic conflict','portal',7037 FROM portal_http.portal_checkout WHERE id=$1;UPDATE portal_http.portal_checkout SET fulfillment_state='attempting',attempt_token=$2,attempt_started_at=NOW()-INTERVAL '2 minutes',generation=1 WHERE id=$1`, pgx.QueryExecModeSimpleProtocol, intent.ID, uuid.New()); err != nil {
					t.Fatal(err)
				}
			}
			var creates atomic.Int32
			fulfiller := checkout.NewFulfiller(f.pool, func(context.Context, pgx.Tx, string, transaction.PortalCreate) (transaction.CreateResult, error) {
				creates.Add(1)
				return transaction.CreateResult{}, errors.New("synthetic definite failure")
			})
			for i := 0; i < 3; i++ {
				if err := fulfiller.Process(ctx, "portal_http", intent.ID); err != nil {
					t.Fatal(err)
				}
			}
			dist := t.TempDir()
			var router http.Handler
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasPrefix(r.URL.Path, "/_portal-api/") {
					router.ServeHTTP(w, r)
					return
				}
				if strings.HasPrefix(r.URL.Path, "/assets/") {
					http.FileServer(http.Dir(dist)).ServeHTTP(w, r)
					return
				}
				w.Header().Set("Cache-Control", "no-store")
				http.ServeFile(w, r, filepath.Join(dist, "index.html"))
			}))
			defer server.Close()
			h, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: server.URL, CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}})
			if err != nil {
				t.Fatal(err)
			}
			routes := chi.NewRouter()
			h.RegisterRoutes(routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
			router = routes
			bounded, cancel := context.WithTimeout(ctx, 60*time.Second)
			defer cancel()
			build := exec.CommandContext(bounded, "node", "node_modules/vite/bin/vite.js", "build", "--outDir", dist)
			build.Dir = filepath.Clean(filepath.Join(portalTestDirectory(t), "../../../atlas-portal"))
			if out, err := build.CombinedOutput(); err != nil {
				t.Fatalf("failure SPA build: %s", out)
			}
			command := exec.CommandContext(bounded, "node", "browser/spa-failure.mjs")
			command.Dir = portalTestDirectory(t)
			var stderr bytes.Buffer
			command.Stderr = &stderr
			stdin, err := command.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdout, err := command.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { stdin.Close(); command.Process.Kill() }()
			json.NewEncoder(stdin).Encode(map[string]string{"origin": server.URL, "id": intent.ID.String(), "mode": mode})
			scan := bufio.NewScanner(stdout)
			if !scan.Scan() || scan.Text() != "BOOTSTRAPPED" {
				command.Wait()
				t.Fatalf("failure browser bootstrap: %s", stderr.String())
			}
			if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.portal_browser_link(checkout_id,browser_id,kind,expires_at) SELECT $1,id,'buyer',NOW()+INTERVAL '1 day' FROM master.portal_browser ORDER BY created_at DESC LIMIT 1`, intent.ID); err != nil {
				t.Fatal(err)
			}
			json.NewEncoder(stdin).Encode(map[string]bool{"linked": true})
			var output []string
			for scan.Scan() {
				output = append(output, scan.Text())
			}
			if err := command.Wait(); err != nil {
				t.Fatalf("failure browser assertions: %s", stderr.String())
			}
			if !strings.Contains(strings.Join(output, "\n"), "PASS portal SPA failure") {
				t.Fatal("failure assertions missing")
			}
			want := int32(1)
			if mode == "unknown" {
				want = 0
			}
			if creates.Load() != want {
				t.Fatal("failure UI retried Atlas create")
			}
		})
	}
}

func TestPortalSPAAccountRealBrowser(t *testing.T) {
	f := newCapacityFixture(t)
	crypto, id, ap := hotpAccess(t, f)
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_inbox=true WHERE platform_product_id=1;INSERT INTO portal_http.portal_listing_subject(platform_product_id,email_subject_id) VALUES(1,1);INSERT INTO portal_http.portal_login_step(id,platform_product_id,position,title,description) VALUES(gen_random_uuid(),1,0,'Synthetic guide','Synthetic current instructions')`); err != nil {
		t.Fatal(err)
	}
	dist := t.TempDir()
	var router http.Handler
	var external atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/exfil" {
			external.Add(1)
			w.WriteHeader(404)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/_portal-api/") {
			router.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			http.FileServer(http.Dir(dist)).ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(dist, "index.html"))
	}))
	defer server.Close()
	handler, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: server.URL, CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, OTPCrypto: crypto})
	if err != nil {
		t.Fatal(err)
	}
	routes := chi.NewRouter()
	handler.RegisterRoutes(routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	router = routes
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	build := exec.CommandContext(bounded, "node", "node_modules/vite/bin/vite.js", "build", "--outDir", dist)
	build.Dir = filepath.Clean(filepath.Join(portalTestDirectory(t), "../../../atlas-portal"))
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("SPA account build: %s", out)
	}
	command := exec.CommandContext(bounded, "node", "browser/spa-account.mjs")
	command.Dir = portalTestDirectory(t)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	stdin, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stdin.Close(); command.Process.Kill() }()
	json.NewEncoder(stdin).Encode(map[string]string{"origin": server.URL, "id": id, "ap": ap, "artifacts": os.Getenv("PORTAL_SPA_ARTIFACT_DIR")})
	scan := bufio.NewScanner(stdout)
	if !scan.Scan() || scan.Text() != "OPENED" {
		command.Wait()
		t.Fatalf("SPA account open failed: %s", stderr.String())
	}
	body := `<script>parent.SYNTHETIC_RAW_CANARY='stolen';fetch('` + server.URL + `/exfil')</script><img src="` + server.URL + `/exfil"><p>Synthetic SPA RAW content</p>`
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.email_message_ts(tenant_id,from_email,subject,email_date,parsed_data,extract_method) VALUES('portal_http','transaction@example.test','Synthetic login',clock_timestamp(),$1,'RAW')`, body); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.email_message_ts(tenant_id,from_email,subject,email_date,parsed_data,extract_method) VALUES('portal_http','transaction@example.test','Synthetic login',clock_timestamp(),'Synthetic extracted login code','REGEX'),('portal_http','other@example.test','Synthetic login',clock_timestamp(),'OTHER-MAILBOX-CANARY','REGEX'),('portal_http','transaction@example.test','Unselected subject',clock_timestamp(),'OTHER-SUBJECT-CANARY','REGEX')`); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"seeded": true})
	if !scan.Scan() || scan.Text() != "TOTP" {
		command.Wait()
		t.Fatalf("SPA HOTP/RAW failed: %s", stderr.String())
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.otp SET otp_type='totp',period=6,counter=NULL WHERE account_id=1`); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"totp": true})
	if !scan.Scan() || scan.Text() != "OPTIONS" {
		command.Wait()
		t.Fatalf("SPA TOTP rollover failed: %s", stderr.String())
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET enable_otp=false,enable_inbox=false WHERE platform_product_id=1;UPDATE portal_http.portal_login_step SET description='Synthetic updated instructions'`); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"options": true})
	if !scan.Scan() || scan.Text() != "EXPIRE" {
		command.Wait()
		t.Fatalf("SPA account security failed: %s", stderr.String())
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.portal_access SET access_expires_at=clock_timestamp()+INTERVAL '2 seconds' WHERE checkout_id=$1`, id); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"expiring": true})
	var output []string
	for scan.Scan() {
		output = append(output, scan.Text())
	}
	if err := command.Wait(); err != nil {
		t.Fatalf("SPA account expiry failed: %s", stderr.String())
	}
	if external.Load() != 0 {
		t.Fatal("RAW exfil resource loaded")
	}
	if !strings.Contains(strings.Join(output, "\n"), "PASS portal SPA account") {
		t.Fatal("SPA account assertions missing")
	}
	var users, counter int
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user),(SELECT count(*) FROM portal_http.portal_hotp_operation)`).Scan(&users, &counter); err != nil || users != 1 || counter != 1 {
		t.Fatalf("claim/HOTP duplicated effect: users%d counter%d err%v", users, counter, err)
	}
}

func TestPortalSPABootstrapRealBrowser(t *testing.T) {
	f := newCapacityFixture(t)
	ctx := context.Background()
	var providerCalls atomic.Int32
	var providerPayment atomic.Pointer[checkout.Payment]
	provider := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		providerCalls.Add(1)
		var body struct {
			Reference string `json:"reference_id"`
			Amount    int64  `json:"amount"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			w.WriteHeader(400)
			return
		}
		if body.Amount != 5900 {
			t.Error("SPA didn't apply literal SAVE15 principal")
		}
		w.Header().Set("Content-Type", "application/json")
		payment := checkout.Payment{OrderID: testnotipay.Order(body.Reference), ID: "synthetic-spa-payment", Kind: "payment", MerchantCode: "fixture", MerchantName: "Synthetic merchant", Mode: "qris_payload", Reference: body.Reference, Amount: body.Amount, UniqueCode: 37, Total: body.Amount + 37, QRISPayload: "SYNTHETIC-SPA-QR-NOT-PAYABLE", Status: "pending", StatusVersion: 1, CreatedAt: time.Now().UTC(), ExpiresAt: time.Now().UTC().Add(time.Minute), CheckingEndsAt: time.Now().UTC().Add(2 * time.Minute)}
		providerPayment.Store(&payment)
		json.NewEncoder(w).Encode(testnotipay.Representation(payment))
	}))
	defer provider.Close()
	dist := t.TempDir()
	var router http.Handler
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_portal-api/") {
			router.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			http.FileServer(http.Dir(dist)).ServeHTTP(w, r)
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		http.ServeFile(w, r, filepath.Join(dist, "index.html"))
	}))
	defer server.Close()
	handler, err := portal.NewHandler(f.pool, portal.Options{PublicOrigin: server.URL, CurrentKeyVersion: 1, Keys: map[int][]byte{1: bytes.Repeat([]byte{42}, 32)}, CheckoutRedis: checkoutRedis(t), NotipayOrigin: provider.URL, NotipayTransport: provider.Client().Transport})
	if err != nil {
		t.Fatal(err)
	}
	routes := chi.NewRouter()
	handler.RegisterRoutes(routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	router = routes
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	project := filepath.Clean(filepath.Join(portalTestDirectory(t), "../../../atlas-portal"))
	build := exec.CommandContext(bounded, "node", "node_modules/vite/bin/vite.js", "build", "--outDir", dist)
	build.Dir = project
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("portal fixture build failed: %s", out)
	}
	command := exec.CommandContext(bounded, "node", "browser/spa.mjs")
	command.Dir = portalTestDirectory(t)
	input, _ := json.Marshal(map[string]string{"origin": server.URL, "artifacts": os.Getenv("PORTAL_SPA_ARTIFACT_DIR")})
	command.Stdin = bytes.NewReader(input)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("portal SPA browser failed: %s", out)
	} else if !strings.Contains(string(out), "PASS portal SPA bootstrap") {
		t.Fatal("browser assertions missing")
	}
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","theme":"dark","sales_enabled":true}`, 200)
	f.request("POST", "/promo", `{"code":"SAVE15","discount_type":"percent","discount_value":15}`, 201)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET allow_generate=false`); err != nil {
		t.Fatal(err)
	}
	stock := exec.CommandContext(bounded, "node", "browser/spa-stock.mjs")
	stock.Dir = portalTestDirectory(t)
	stock.Stdin = bytes.NewReader(input)
	if out, err := stock.CombinedOutput(); err != nil {
		t.Fatalf("SPA no-stock: %s", out)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.account_profile SET allow_generate=true`); err != nil {
		t.Fatal(err)
	}
	commerce := exec.CommandContext(bounded, "node", "browser/commerce.mjs")
	commerce.Dir = portalTestDirectory(t)
	var stderr bytes.Buffer
	commerce.Stderr = &stderr
	stdin, err := commerce.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := commerce.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := commerce.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { stdin.Close(); commerce.Process.Kill() }()
	stdin.Write(append(input, '\n'))
	scan := bufio.NewScanner(stdout)
	if !scan.Scan() || scan.Text() != "CHANGE" {
		commerce.Wait()
		t.Fatalf("SPA quote initial failed: %s", stderr.String())
	}
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET rules=ARRAY['Synthetic changed rule'],revision=revision+1 WHERE platform_product_id=1`); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"changed": true})
	if !scan.Scan() || scan.Text() != "DEADLINE" {
		commerce.Wait()
		t.Fatalf("SPA commerce payment failed: %s", stderr.String())
	}
	var portalID, checkoutID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id,id FROM portal_http.portal_checkout WHERE notipay_id='synthetic-spa-payment'`).Scan(&portalID, &checkoutID); err != nil {
		t.Fatal(err)
	}
	payment := *providerPayment.Load()
	if err := f.pool.QueryRow(ctx, `UPDATE portal_http.portal_checkout SET expires_at=clock_timestamp()-INTERVAL '1 millisecond' WHERE id=$1 RETURNING expires_at`, checkoutID).Scan(&payment.ExpiresAt); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"deadline": true})
	if !scan.Scan() || scan.Text() != "PAID" {
		commerce.Wait()
		t.Fatalf("SPA QR deadline: %s", stderr.String())
	}
	payment.Status = "success"
	payment.StatusVersion = 2
	eventID := uuid.New().String()
	event, _ := json.Marshal(testnotipay.Event(eventID, "payment.success", time.Now().UTC(), payment))
	signedNotipayRequest(t, f, portalID, event, eventID, "synthetic", 204)
	if err := checkout.NewFulfiller(f.pool, nil).Process(ctx, "portal_http", checkoutID); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"fulfilled": true})
	if !scan.Scan() || scan.Text() != "DISABLE" {
		commerce.Wait()
		t.Fatalf("SPA AP preview: %s", stderr.String())
	}
	f.tenantRequest("PUT", `{"revision":2,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","theme":"dark","sales_enabled":false}`, 200)
	if _, err := f.pool.Exec(ctx, `UPDATE portal_http.platform_product_portal SET active=false,revision=revision+1 WHERE platform_product_id=1`); err != nil {
		t.Fatal(err)
	}
	json.NewEncoder(stdin).Encode(map[string]bool{"disabled": true})
	var output []string
	for scan.Scan() {
		output = append(output, scan.Text())
	}
	if err := commerce.Wait(); err != nil {
		t.Fatalf("SPA commerce fulfillment failed: %s", stderr.String())
	}
	if !strings.Contains(strings.Join(output, "\n"), "PASS portal SPA commerce") {
		t.Fatal("commerce assertions missing")
	}
	if providerCalls.Load() != 1 {
		t.Fatalf("SPA issued provider create%d times", providerCalls.Load())
	}
}
