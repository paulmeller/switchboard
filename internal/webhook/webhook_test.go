package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"switchboard/internal/config"
	"switchboard/internal/jobs"
)

func TestSignature(t *testing.T) {
	key := rand.Text()
	body := []byte("payload")
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write(body)
	sig := fmt.Sprintf("sha256=%x", mac.Sum(nil))
	if !VerifySignature(key, body, sig) || VerifySignature(key, []byte("changed"), sig) || VerifySignature(key, body, "") || VerifySignature("", body, signature("", body)) {
		t.Fatal("signature verification")
	}
}

func TestDelivery(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Switchboard-Signature-256") != "" {
			t.Error("unexpected signature")
		}
		switch r.URL.Path {
		case "/slow":
			time.Sleep(80 * time.Millisecond)
		case "/redirect":
			http.Redirect(w, r, "/", 307)
		default:
			http.Error(w, "private response", 503)
		}
	}))
	defer srv.Close()
	cfg := config.Webhook{URL: srv.URL, Timeout: "2s", SecretEnv: "KEY", Events: []string{"failed"}}
	for _, state := range []string{"ok", "running", "needs_input"} {
		if err := Send(cfg, "", "exec", jobs.Record{State: state}); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct{ path, timeout, want string }{{"", "2s", "HTTP 503"}, {"/redirect", "2s", "HTTP 307"}, {"/slow", "10ms", "timeout"}} {
		cfg.URL, cfg.Timeout = srv.URL+tc.path, tc.timeout
		if err := Send(cfg, "", "exec", jobs.Record{State: "failed"}); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v", tc.path, err)
		}
	}
}
