package portal_test

import (
	"atlas-api/internal/middleware"
	"atlas-api/internal/modules/accountselection"
	"atlas-api/internal/modules/media"
	"bytes"
	"context"
	"encoding/base32"
	"encoding/base64"
	"encoding/json"
	"github.com/google/uuid"
	"image"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestPortalDashboardConfigRealAuthenticatedBrowser(t *testing.T) {
	f := newCapacityFixture(t)
	mediaHandler, err := media.NewHandler(f.pool, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	mediaHandler.RegisterRoutes(f.routes, middleware.NewAuthMiddleware(f.pool, "synthetic-superadmin"))
	ctx := context.Background()
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.email_subject(subject,context,extract_method) SELECT 'Synthetic subject '||n,'synthetic','RAW' FROM generate_series(1,55) n`); err != nil {
		t.Fatal(err)
	}
	f.tenantRequest("PUT", `{"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","api_key":"cp10-canary-notipay-secret","webhook_secret":"cp10-canary-hook-secret","merchant_code":"fixture","revision":1}`, 200)
	random := uuid.New()
	ap := "AP" + base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(random[:])
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.transaction_ts(id,customer,platform,total_price) VALUES($1,'Synthetic AP customer','portal',7037)`, ap); err != nil {
		t.Fatal(err)
	}
	if found := f.request("GET", "/transaction?search="+ap, "", 200)["data"].([]any); len(found) != 1 {
		t.Fatal("AP search didn't return portal transaction")
	}
	f.request("POST", "/platform-product", `{"platform":"Shopee","name":"Synthetic old Shopee","variant":"Legacy variant","product_variant_id":"1"}`, 201)
	hold := capacityCheckout(t, f)
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	if _, err := accountselection.Reserve(ctx, tx, "portal_http", hold, 1); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	for _, payload := range []map[string]any{f.request("GET", "/account?lite=true", "", 200)["data"].([]any)[0].(map[string]any), f.request("GET", "/account/1", "", 200)} {
		if payload["reserved_count"] != float64(1) || payload["physical_free_count"] != float64(4) {
			t.Fatal("account list/detail doesn't project actual Reserved/free totals")
		}
	}
	dist := t.TempDir()
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_portal-media/") {
			f.routes.ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/_tenant-api/") {
			http.StripPrefix("/_tenant-api", f.routes).ServeHTTP(w, r)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			http.FileServer(http.Dir(dist)).ServeHTTP(w, r)
			return
		}
		http.ServeFile(w, r, filepath.Join(dist, "index.html"))
	}))
	defer server.Close()
	bounded, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	dashboard := filepath.Clean(filepath.Join(portalTestDirectory(t), "../../../atlas-dashboard"))
	build := exec.CommandContext(bounded, "node", "node_modules/vite/bin/vite.js", "build", "--mode", "portal-test", "--outDir", dist)
	build.Dir = dashboard
	build.Env = append(os.Environ(), "VITE_MASTER_URL="+server.URL+"/_tenant-api", "VITE_AGGREGATOR_URL="+server.URL+"/_tenant-api")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("dashboard fixture build failed: %s", out)
	}
	command := exec.CommandContext(bounded, "node", "browser/dashboard.mjs")
	command.Dir = portalTestDirectory(t)
	var imageData bytes.Buffer
	if err := png.Encode(&imageData, image.NewNRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	input, _ := json.Marshal(map[string]string{"origin": server.URL, "tenant": "portal_http", "token": f.token, "png": base64.StdEncoding.EncodeToString(imageData.Bytes()), "ap": ap, "artifacts": os.Getenv("PORTAL_DASHBOARD_ARTIFACT_DIR")})
	command.Stdin = bytes.NewReader(input)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("authenticated dashboard browser failed: %s", out)
	} else if !strings.Contains(string(out), "PASS dashboard") {
		t.Fatal("dashboard browser didn't report assertions")
	}
}
