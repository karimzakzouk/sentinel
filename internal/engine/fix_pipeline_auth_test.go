package engine

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitCloneAndCheckout_SendsBasicAuthHeader(t *testing.T) {
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	_ = gitCloneAndCheckout(context.Background(), srv.URL+"/org/private-repo", "", t.TempDir(), "secret-pat-123")
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:secret-pat-123"))
	if gotAuth != want {
		t.Fatalf("Authorization header = %q, want %q", gotAuth, want)
	}
}
