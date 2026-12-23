package grantclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestDeleteEscapesRef: a ref is one path segment, whatever it holds.
func TestDeleteEscapesRef(t *testing.T) {
	var gotPath, gotAuth, gotMethod string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAuth, gotMethod = r.URL.EscapedPath()+"?"+r.URL.RawQuery, r.Header.Get("Authorization"), r.Method
		w.WriteHeader(http.StatusNoContent)
	}))
	defer ts.Close()
	if err := Delete(context.Background(), ts.URL+"/", "tok", "c1", "group", "team/a?b"); err != nil {
		t.Fatal(err)
	}
	if want := "/api/canvases/c1/grants/team%2Fa%3Fb?kind=group"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer tok" || gotMethod != http.MethodDelete {
		t.Errorf("got %s with Authorization %q", gotMethod, gotAuth)
	}
}

// TestRefusals: each way a hub can fail to do the thing is an error, a redirect
// (which net/http would otherwise replay as a GET) included.
func TestRefusals(t *testing.T) {
	tests := []struct {
		name    string
		handler http.HandlerFunc
		want    string
		is      error
	}{
		{name: "json error", want: "hub responded 404: no matching grant", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"no matching grant"}`))
		}},
		{name: "long plain body is cut", want: "(truncated)", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(strings.Repeat("x", 5000)))
		}},
		{name: "unauthorized", is: ErrUnauthorized, want: "rejected the token", handler: func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
		}},
		{name: "redirect is not followed", want: "redirected", handler: func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/elsewhere" {
				t.Error("followed the redirect")
				return
			}
			http.Redirect(w, r, "/elsewhere", http.StatusMovedPermanently)
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ts := httptest.NewServer(tt.handler)
			defer ts.Close()
			err := Delete(context.Background(), ts.URL, "tok", "c1", "link", "ref")
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("err = %v, want it to contain %q", err, tt.want)
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("err = %v, want %v", err, tt.is)
			}
			if len(err.Error()) > 1000 {
				t.Errorf("error is %d bytes long", len(err.Error()))
			}
		})
	}
}
