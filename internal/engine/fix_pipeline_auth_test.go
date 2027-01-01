package engine

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGitCloneAndCheckout_SendsProviderBasicAuthHeader(t *testing.T) {
	cases := []struct {
		provider string
		token    string
		wantUser string
	}{
		{"github", "secret-pat-123", "x-access-token:secret-pat-123"},
		{"gitlab", "glpat-456", "oauth2:glpat-456"},
		{"gitea", "gt-789", "token:gt-789"},
	}
	for _, tc := range cases {
		t.Run(tc.provider, func(t *testing.T) {
			var gotAuth string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth = r.Header.Get("Authorization")
				w.WriteHeader(http.StatusUnauthorized)
			}))
			defer srv.Close()

			_ = gitCloneAndCheckout(context.Background(), srv.URL+"/org/private-repo", nil, t.TempDir(), tc.provider, tc.token)
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte(tc.wantUser))
			if gotAuth != want {
				t.Fatalf("Authorization header = %q, want %q", gotAuth, want)
			}
		})
	}
}
