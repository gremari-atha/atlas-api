package portal_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"atlas-api/internal/modules/checkout"
	"github.com/google/uuid"
)

func TestPortalContainerHTTPSNavigationAndRestart(t *testing.T) {
	f := newCapacityFixture(t)
	network := os.Getenv("PORTAL_TEST_NETWORK")
	if !strings.HasPrefix(network, "atlas-portal-test-") || !strings.HasSuffix(network, "_default") {
		t.Fatal("disposable portal Docker network required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	docker := func(args ...string) []byte {
		t.Helper()
		command := exec.CommandContext(ctx, "docker", args...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("owned container operation %s failed: %s", args[0], output)
		}
		return output
	}
	root := filepath.Clean(filepath.Join(portalTestDirectory(t), "../../.."))
	suffix := strings.ReplaceAll(uuid.New().String(), "-", "")
	api := "portal-stack-api-" + suffix
	web := "portal-stack-web-" + suffix
	proxy := "portal-stack-proxy-" + suffix
	apiImage := "portal-stack-test-" + suffix + ":api"
	webImage := "portal-stack-test-" + suffix + ":web"
	volume := "portal-stack-media-" + suffix
	restoreVolume := "portal-stack-media-restore-" + suffix
	restoreDB := "portal_restore_" + suffix
	t.Cleanup(func() {
		exec.Command("docker", "rm", "-f", proxy, web, api).CombinedOutput()
		exec.Command("docker", "volume", "rm", volume).CombinedOutput()
		exec.Command("docker", "volume", "rm", restoreVolume).CombinedOutput()
		exec.Command("docker", "image", "rm", apiImage, webImage).CombinedOutput()
	})
	docker("build", "-t", apiImage, filepath.Join(root, "atlas-api"))
	docker("build", "-t", webImage, filepath.Join(root, "atlas-portal"))
	dynamic := map[string]any{"http": map[string]any{"routers": map[string]any{
		"api": map[string]any{"rule": "Host(`127.0.0.1`) && (Path(`/_portal-api`) || PathPrefix(`/_portal-api/`) || Path(`/_portal-media`) || PathPrefix(`/_portal-media/`))", "priority": 200, "entryPoints": []string{"websecure"}, "tls": map[string]any{}, "service": "api"},
		"web": map[string]any{"rule": "Host(`127.0.0.1`)", "priority": 10, "entryPoints": []string{"websecure"}, "tls": map[string]any{}, "service": "web"}}, "services": map[string]any{
		"api": map[string]any{"loadBalancer": map[string]any{"servers": []map[string]string{{"url": "http://" + api + ":5000"}}}},
		"web": map[string]any{"loadBalancer": map[string]any{"servers": []map[string]string{{"url": "http://" + web + ":8080"}}}}}}}
	path := filepath.Join(t.TempDir(), "dynamic.yml")
	body, _ := json.Marshal(dynamic)
	if err := os.WriteFile(path, body, 0644); err != nil {
		t.Fatal(err)
	}
	// Docker reallocates unspecified host ports on restart. Select a loopback
	// port explicitly so the browser origin and host-only cookie remain stable.
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	published := listener.Addr().String()
	listener.Close()
	docker("run", "-d", "--name", proxy, "--network", network, "-p", published+":8443", "--mount", "type=bind,src="+path+",dst=/etc/traefik/dynamic.yml,readonly", "traefik:v3.7.6@sha256:21a3d83696379bac6434bb32e1dde0aff0e84ef2abd053ed3db87d3f45e749b2", "--entrypoints.websecure.address=:8443", "--providers.file.filename=/etc/traefik/dynamic.yml", "--log.level=ERROR")
	port := strings.TrimSpace(string(docker("port", proxy, "8443/tcp")))
	if !strings.HasPrefix(port, "127.0.0.1:") {
		t.Fatal("proxy not bound loopback")
	}
	origin := "https://" + port
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{42}, 32))
	otp := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32))
	gateway := strings.TrimSpace(string(docker("network", "inspect", network, "--format", "{{(index .IPAM.Config 0).Gateway}}")))
	if ip := net.ParseIP(gateway); ip == nil || !ip.IsPrivate() {
		t.Fatal("disposable bridge private gateway required")
	}
	providerOrigin, ca, provider := newContainerProvider(t, gateway, t.TempDir())
	docker("volume", "create", volume)
	runAPI := func(dbName, mediaVolume string) {
		docker("run", "-d", "--name", api, "--network", network, "-p", "127.0.0.1::5000", "--mount", "type=volume,src="+mediaVolume+",dst=/app/data/portal-media", "--mount", "type=bind,src="+ca+",dst=/fixture-ca.pem,readonly", "-e", "SSL_CERT_FILE=/fixture-ca.pem", "-e", "PORTAL_NOTIPAY_ORIGIN="+providerOrigin, "-e", "DATABASE_URL=postgres://portal_test:portal_test_synthetic_only@database:5432/"+dbName+"?sslmode=disable", "-e", "REDIS_URL=redis://redis:6379/15", "-e", "OTP_ENCRYPTION_KEY="+otp, "-e", "PORTAL_SECRETS_KEY="+key, "-e", "PORTAL_PUBLIC_ORIGIN="+origin, "-e", "PORTAL_ROUTES_ENABLED=true", "-e", "PORTAL_JOBS_ENABLED=true", "-e", "PORTAL_INTERNAL_ADDR=0.0.0.0:5002", apiImage)
	}
	runAPI("atlas_portal_test", volume)
	docker("run", "-d", "--name", web, "--network", network, "-e", "PORTAL_INTERNAL_UPSTREAM="+api+":5002", webImage)
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, Timeout: 5 * time.Second}
	deadline := time.NewTimer(30 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
ready:
	for {
		select {
		case <-deadline.C:
			t.Fatal("actual proxy/API did not become ready")
		case <-tick.C:
			response, err := client.Get(origin + "/capacity-shop")
			if err == nil {
				response.Body.Close()
				if response.StatusCode == 200 {
					break ready
				}
			}
		}
	}
	for _, test := range []struct {
		path string
		want int
	}{
		{"/", 404}, {"/unknown-shop", 404}, {"/unknown-shop/document", 404}, {"/capacity-shop/unknown-document", 404}, {"/assets/unknown.js", 404}, {"/index.html", 404}, {"/_portal-navigation", 404}, {"/_portal-internal/navigation", 404}, {"/capacity-shop", 200}, {"/capacity-shop/listings/1", 200}, {"/_portal-api/v1/portals/capacity-shop/config", 200}, {"/_portal-api/v1/unknown", 404}, {"/_portal-media/unknown.png", 404},
	} {
		response, err := client.Get(origin + test.path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(response.Body)
		response.Body.Close()
		if response.StatusCode != test.want {
			t.Errorf("actual proxy path%s got%d want%d", test.path, response.StatusCode, test.want)
		}
		if strings.HasPrefix(test.path, "/_portal-api") && strings.Contains(string(body), "<html") {
			t.Fatal("API fell through to SPA")
		}
	}
	command := exec.CommandContext(ctx, "node", "browser/spa.mjs")
	command.Dir = portalTestDirectory(t)
	artifacts := os.Getenv("PORTAL_SPA_ARTIFACT_DIR")
	if artifacts != "" {
		artifacts = filepath.Join(artifacts, "container")
	}
	input, _ := json.Marshal(map[string]string{"origin": origin, "true404": "true", "artifacts": artifacts})
	command.Stdin = bytes.NewReader(input)
	if output, err := command.CombinedOutput(); err != nil {
		t.Fatalf("actual proxy browser: %s", output)
	}
	admin := "http://" + strings.TrimSpace(string(docker("port", api, "5000/tcp")))
	mediaID, mediaURL := uploadContainerMedia(t, admin, f.token)
	f.tenantRequest("PUT", `{"revision":1,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":true,"logo_media_id":"`+mediaID+`"}`, 200)
	if _, err := f.pool.Exec(ctx, `INSERT INTO portal_http.portal_login_step(id,platform_product_id,position,title,description,image_media_id) VALUES(gen_random_uuid(),1,0,'Synthetic container guide','Synthetic actual proxy instructions',$1)`, mediaID); err != nil {
		t.Fatal(err)
	}
	response, err := client.Get(origin + mediaURL)
	if err != nil {
		t.Fatal(err)
	}
	originalMedia, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || len(originalMedia) == 0 {
		t.Fatal("actual proxy did not serve uploaded Media")
	}
	commerce := exec.CommandContext(ctx, "node", "browser/container.mjs")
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
	if !scan.Scan() || scan.Text() != "PAYMENT" {
		commerce.Wait()
		t.Fatalf("container browser checkout: %s", stderr.String())
	}
	payment, calls := provider.success()
	if calls != 1 {
		t.Fatal("container created multiple provider payments")
	}
	// Rollback-safe sales-off preserves a paid checkout's worker/callback/access.
	f.tenantRequest("PUT", `{"revision":2,"slug":"capacity-shop","brand_name":"Synthetic shop","whatsapp":"+628123456789","sales_enabled":false,"logo_media_id":"`+mediaID+`"}`, 200)
	for _, route := range []string{"/capacity-shop", "/_portal-api/v1/portals/capacity-shop/catalog"} {
		result, err := client.Get(origin + route)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(result.Body)
		result.Body.Close()
		if result.StatusCode != 200 {
			t.Fatal("sales-off changed known portal to non200")
		}
		if strings.HasSuffix(route, "/catalog") {
			var catalog struct {
				Data []json.RawMessage `json:"data"`
			}
			if json.Unmarshal(body, &catalog) != nil || len(catalog.Data) != 0 {
				t.Fatal("sales-off catalog still sells")
			}
		}
	}
	var portalID uuid.UUID
	if err := f.pool.QueryRow(ctx, `SELECT portal_id FROM portal_http.portal_config`).Scan(&portalID); err != nil {
		t.Fatal(err)
	}
	eventID := uuid.New().String()
	event, _ := json.Marshal(checkout.Event{ID: eventID, Type: "payment.success", ContractVersion: 1, OccurredAt: time.Now().UTC(), Payment: payment})
	sendEvent := func() {
		t.Helper()
		stamp := fmt.Sprint(time.Now().Unix())
		mac := hmac.New(sha256.New, []byte("synthetic"))
		mac.Write([]byte(stamp + "."))
		mac.Write(event)
		request, _ := http.NewRequest("POST", origin+"/_portal-api/v1/webhooks/notipay/"+portalID.String(), bytes.NewReader(event))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Atlas-Event-Id", eventID)
		request.Header.Set("X-Atlas-Timestamp", stamp)
		request.Header.Set("X-Atlas-Signature", "v1="+hex.EncodeToString(mac.Sum(nil)))
		result, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		result.Body.Close()
		if result.StatusCode != 204 {
			t.Fatalf("actual proxy signed event status%d", result.StatusCode)
		}
	}
	sendEvent()
	json.NewEncoder(stdin).Encode(map[string]bool{"paid": true})
	if !scan.Scan() || scan.Text() != "OPENED" {
		commerce.Wait()
		t.Fatalf("actual worker fulfillment: %s", stderr.String())
	}
	var deadlineBefore time.Time
	var checkoutID string
	if err := f.pool.QueryRow(ctx, `SELECT checkout_id,access_expires_at FROM portal_http.portal_access`).Scan(&checkoutID, &deadlineBefore); err != nil {
		t.Fatal(err)
	}
	docker("restart", "--time", "10", api)
	restarted := time.NewTimer(20 * time.Second)
	defer restarted.Stop()
	restartTick := time.NewTicker(100 * time.Millisecond)
	defer restartTick.Stop()
readyAgain:
	for {
		select {
		case <-restarted.C:
			t.Fatal("restarted API not ready")
		case <-restartTick.C:
			result, err := client.Get(origin + "/_portal-api/v1/portals/capacity-shop/config")
			if err == nil {
				result.Body.Close()
				if result.StatusCode == 200 {
					break readyAgain
				}
			}
		}
	}
	sendEvent()
	json.NewEncoder(stdin).Encode(map[string]bool{"restarted": true})
	if !scan.Scan() || scan.Text() != "RESTARTED" {
		commerce.Wait()
		t.Fatalf("container browser restart: %s", stderr.String())
	}
	response, err = client.Get(origin + mediaURL)
	if err != nil {
		t.Fatal(err)
	}
	restoredMedia, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || !bytes.Equal(originalMedia, restoredMedia) {
		t.Fatal("Media changed after API restart")
	}
	var count int
	var deadlineAfter time.Time
	if err := f.pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM portal_http.account_user),access_expires_at FROM portal_http.portal_access WHERE checkout_id=$1`, checkoutID).Scan(&count, &deadlineAfter); err != nil || count != 1 || !deadlineAfter.Equal(deadlineBefore) {
		t.Fatal("restart/event replay changed user/deadline")
	}
	database := restorePortalContainerSnapshot(t, ctx, docker, network, api, web, proxy, apiImage, restoreVolume, restoreDB, origin, mediaURL, originalMedia, client, runAPI)
	sendEvent()
	json.NewEncoder(stdin).Encode(map[string]bool{"restored": true})
	var output []string
	for scan.Scan() {
		output = append(output, scan.Text())
	}
	if err := commerce.Wait(); err != nil {
		t.Fatalf("container browser restore: %s", stderr.String())
	}
	if !strings.Contains(strings.Join(output, "\n"), "PASS container browser") {
		t.Fatal("container browser assertions missing")
	}
	if count := strings.TrimSpace(string(docker("exec", database, "psql", "-U", "portal_test", "-d", restoreDB, "-At", "-v", "ON_ERROR_STOP=1", "-c", `SELECT count(*) FROM portal_http.account_user`))); count != "1" {
		t.Fatal("restore/event replay created another user")
	}
	assertContainerPortalSecurity(t, origin, api, web, proxy, client, docker)
	t.Log("actual images/TLS proxy: true404, bootstrap, synthetic payment, sales-off, worker, replay, restart, DB+Media restore, fixed browser deadline, Origin/CSRF, security headers and log canaries passed")
}
