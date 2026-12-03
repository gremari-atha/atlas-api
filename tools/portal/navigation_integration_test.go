package portal_test

import (
	"context"
	"net/http/httptest"
	"testing"
)

func TestPortalInternalNavigationRegistryOnlyAndFailClosed(t *testing.T) {
	f := newCapacityFixture(t)
	internal := f.handler.InternalHandler()
	for _, test := range []struct {
		uri  string
		want int
	}{
		{"/capacity-shop", 204}, {"/capacity-shop/", 204}, {"/capacity-shop/listings/1", 204}, {"/capacity-shop/checkouts/00000000-0000-4000-8000-000000000001", 204},
		{"/", 403}, {"/unknown-shop", 403}, {"/unknown-shop/document", 403}, {"/assets/app.js", 403}, {"/capacity-shop/unknown-document", 403}, {"/capacity-shop/listings/not-a-number", 403}, {"/capacity-shop/checkouts/not-a-uuid", 403}, {"https://hostile.test/capacity-shop", 403}, {"/capacity-shop?transaction_id=AP-SYNTHETIC", 403}, {"/%63apacity-shop", 403},
	} {
		req := httptest.NewRequest("GET", "/navigation", nil)
		req.Header.Set("X-Original-URI", test.uri)
		result := httptest.NewRecorder()
		internal.ServeHTTP(result, req)
		if result.Code != test.want {
			t.Errorf("navigation URI %q status%d want%d", test.uri, result.Code, test.want)
		}
	}
	req := httptest.NewRequest("GET", "/_portal-internal/navigation", nil)
	req.Header.Set("X-Original-URI", "/capacity-shop")
	result := httptest.NewRecorder()
	f.routes.ServeHTTP(result, req)
	if result.Code != 404 {
		t.Fatal("internal navigation exposed on public API")
	}
	req = httptest.NewRequest("GET", "/navigation", nil)
	req.Header.Set("X-Original-URI", "/capacity-shop")
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	result = httptest.NewRecorder()
	internal.ServeHTTP(result, req.WithContext(ctx))
	if result.Code != 503 {
		t.Fatal("registry database error not fail closed503")
	}
}
