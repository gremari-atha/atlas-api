package portal_test

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

func assertContainerPortalSecurity(t *testing.T, origin, api, web, proxy string, client *http.Client, docker func(...string) []byte) {
	t.Helper()
	const canary = "SYNTHETIC_CP12_PRIVATE_CANARY"
	for _, route := range []string{"/_portal-api/v1/portals/capacity-shop/bootstrap", "/_portal-api/v1/portals/capacity-shop/claims"} {
		request, _ := http.NewRequest("POST", origin+route, bytes.NewBufferString(`{"transaction_id":"`+canary+`"}`))
		request.Header.Set("Origin", "https://hostile.example.invalid")
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-Request-ID", canary)
		request.Header.Set("X-Tenant-ID", canary)
		request.Header.Set("Authorization", canary)
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 403 || response.Header.Get("Access-Control-Allow-Origin") != "" {
			t.Fatal("actual proxy accepted hostile origin or reflected credentialed CORS")
		}
	}
	bootstrap, _ := http.NewRequest("POST", origin+"/_portal-api/v1/portals/capacity-shop/bootstrap", bytes.NewBufferString(`{}`))
	bootstrap.Header.Set("Origin", origin)
	bootstrap.Header.Set("Content-Type", "application/json")
	boot, err := client.Do(bootstrap)
	if err != nil {
		t.Fatal(err)
	}
	boot.Body.Close()
	if boot.StatusCode != 200 || len(boot.Cookies()) != 1 {
		t.Fatal("same-origin bootstrap failed")
	}
	for _, token := range []string{"", canary} {
		request, _ := http.NewRequest("POST", origin+"/_portal-api/v1/portals/capacity-shop/claims", bytes.NewBufferString(`{"transaction_id":"`+canary+`"}`))
		request.Header.Set("Origin", origin)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", token)
		request.AddCookie(boot.Cookies()[0])
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 403 {
			t.Fatal("actual proxy accepted missing/forged CSRF")
		}
	}
	for _, path := range []string{"/_portal-api/" + canary + "?claim=" + canary, "/" + canary + "?claim=" + canary} {
		request, _ := http.NewRequest("GET", origin+path, nil)
		request.Header.Set("X-Original-URI", "/capacity-shop")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		response.Body.Close()
		if response.StatusCode != 404 {
			t.Fatal("spoofed internal URI escaped public404")
		}
	}
	response, err := client.Get(origin + "/capacity-shop")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(response.Body)
	response.Body.Close()
	if response.StatusCode != 200 || response.Header.Get("Cache-Control") != "no-store" || response.Header.Get("Content-Security-Policy") == "" || response.Header.Get("Referrer-Policy") != "no-referrer" || !bytes.Contains(body, []byte("/assets/")) {
		t.Fatal("actual document security headers missing")
	}
	for _, name := range []string{api, web, proxy} {
		logs := docker("logs", name)
		if bytes.Contains(logs, []byte(canary)) || bytes.Contains(logs, []byte("synthetic-only")) || bytes.Contains(logs, []byte("transaction@example.test")) {
			t.Fatal("sensitive canary leaked into container logs")
		}
	}
	inspect := string(docker("inspect", api, "--format", "{{json .NetworkSettings.Ports}}"))
	if strings.Contains(inspect, "5002/tcp") {
		t.Fatal("internal registry port published")
	}
}
