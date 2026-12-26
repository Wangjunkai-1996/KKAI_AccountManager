package login

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDirectPublicIPv4(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("HTTPS_PROXY", "http://127.0.0.1:1")
	for _, tc := range []struct {
		body   string
		status int
		ok     bool
	}{
		{"51.81.109.154\n", 200, true}, {"10.0.0.1", 200, false}, {"::1", 200, false}, {"2001:db8::1", 200, false}, {"invalid", 200, false}, {strings.Repeat(" ", 65) + "51.81.109.154", 200, false}, {"51.81.109.154", 503, false}, {"51.81.109.154", 302, false},
	} {
		t.Run(tc.body[:min(len(tc.body), 16)], func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Location", "http://127.0.0.1:1")
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer server.Close()
			got, err := directPublicIPv4(context.Background(), server.URL)
			if (err == nil) != tc.ok || tc.ok && got != "51.81.109.154" {
				t.Fatalf("ip=%q err=%v", got, err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if ip, err := directPublicIPv4(ctx, server.URL); err == nil || ip != "" {
				t.Fatal("cancellation ignored")
			}
		})
	}
}
