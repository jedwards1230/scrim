package hubhttp

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestNoCredentialThroughARedirect covers every redirect status, including the
// two that would repeat a POST with its body.
func TestNoCredentialThroughARedirect(t *testing.T) {
	hits := 0
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer other.Close()
	for _, code := range []int{301, 302, 303, 307, 308} {
		hub := httptest.NewServer(http.RedirectHandler(other.URL+"/x?t=secret", code))
		req, _ := http.NewRequest(http.MethodPost, hub.URL, strings.NewReader("body"))
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := Client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if err := Redirected(resp); err == nil || !strings.Contains(err.Error(), "the hub's own URL") || strings.Contains(err.Error(), "secret") {
			t.Errorf("%d: Redirected = %v", code, err)
		}
		hub.Close()
	}
	if hits != 0 {
		t.Errorf("the redirect target got %d requests", hits)
	}
}
