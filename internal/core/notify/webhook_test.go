package notify

import (
	"context"
	"encoding/pem"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sentinel-watchdog/sentinel-watchdog/internal/core/config"
)

// webhookChannel returns a channel for url with the configuration defaults
// the loader would apply.
func webhookChannel(url string) config.Channel {
	return config.Channel{
		Name: "ops", Type: config.ChannelWebhook, URL: url, Method: http.MethodPost,
		Timeout: config.Duration(2 * time.Second),
		Headers: map[string]string{"Content-Type": "application/json", "Authorization": "Bearer s3cret"},
	}
}

func newWebhook(t *testing.T, ch config.Channel) *Webhook {
	t.Helper()
	w, err := NewWebhook(ch)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestWebhookDelivers(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, body = r, must(io.ReadAll(r.Body))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	if err := newWebhook(t, webhookChannel(srv.URL+"/hook")).Send(context.Background(), []byte(`{"a":1}`)); err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/hook" || string(body) != `{"a":1}` ||
		got.Header.Get("Authorization") != "Bearer s3cret" || got.Header.Get("User-Agent") != userAgent {
		t.Errorf("request %s %s %q, headers %v", got.Method, got.URL.Path, body, got.Header)
	}
}

func TestWebhookStatusCodes(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		success []int
		want    string // "" = delivered
	}{
		{"2xx by default", http.StatusAccepted, nil, ""},
		{"error status", http.StatusInternalServerError, nil, "answered 500"},
		{"listed code", http.StatusOK, []int{http.StatusOK}, ""},
		{"unlisted 2xx", http.StatusAccepted, []int{http.StatusOK}, "answered 202"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}))
			defer srv.Close()
			ch := webhookChannel(srv.URL)
			ch.SuccessStatusCodes = tt.success
			err := newWebhook(t, ch).Send(context.Background(), nil)
			if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
				t.Errorf("err = %v, want %q", err, tt.want)
			}
		})
	}
}

// A redirect could carry the Authorization header to another host.
func TestWebhookDoesNotFollowRedirects(t *testing.T) {
	var reached atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached.Store(true) }))
	defer other.Close()
	srv := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer srv.Close()
	err := newWebhook(t, webhookChannel(srv.URL)).Send(context.Background(), nil)
	if err == nil || !strings.Contains(err.Error(), "redirects are not followed") || reached.Load() {
		t.Errorf("err = %v, redirect target reached = %v", err, reached.Load())
	}
}

// Audit 1.0 (Codex): after a 101 the body is the raw connection, which
// net/http no longer closes when the request's context ends. A receiver that
// sends one and then nothing must not hold the channel's worker.
func TestWebhookSwitchingProtocolsDoesNotBlock(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := http.NewResponseController(w).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		_, _ = io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: x\r\n\r\n")
		<-release
	}))
	defer srv.Close()
	defer close(release) // runs first: Close waits for the handler
	for name, success := range map[string][]int{"default codes": nil, "101 listed": {http.StatusSwitchingProtocols}} {
		t.Run(name, func(t *testing.T) {
			ch := webhookChannel(srv.URL)
			ch.Timeout = config.Duration(time.Second)
			ch.SuccessStatusCodes = success
			sent := make(chan error, 1)
			go func() { sent <- newWebhook(t, ch).Send(context.Background(), nil) }()
			select {
			case err := <-sent:
				if err == nil || !strings.Contains(err.Error(), "answered 101") {
					t.Errorf("err = %v, want the status refused", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("Send still blocked long after its timeout")
			}
		})
	}
}

// Errors never quote the URL, which often holds a token.
func TestWebhookErrorsDoNotQuoteTheURL(t *testing.T) {
	block := make(chan struct{})
	slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-block }))
	defer slow.Close()
	defer close(block) // runs first: Close waits for the blocked handler
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close() // connections are refused

	tests := []struct{ name, url, want string }{
		{"timeout", slow.URL + "/hooks/s3cret-token", "timed out"},
		{"connection refused", closed.URL + "/hooks/s3cret-token", "request failed"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := webhookChannel(tt.url)
			ch.Timeout = config.Duration(100 * time.Millisecond)
			err := newWebhook(t, ch).Send(context.Background(), nil)
			if err == nil || !strings.Contains(err.Error(), tt.want) || strings.Contains(err.Error(), "s3cret") {
				t.Errorf("err = %v, want %q without the URL", err, tt.want)
			}
		})
	}
}

func TestWebhookTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the rejected handshake is expected
	srv.StartTLS()
	defer srv.Close()
	caFile := filepath.Join(t.TempDir(), "ca.pem")
	pemData := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(caFile, pemData, 0o600); err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name      string
		configure func(*config.Channel)
		ok        bool
	}{
		{"unknown CA", func(*config.Channel) {}, false},
		{"CA bundle", func(c *config.Channel) { c.TLS.CAFile = caFile }, true},
		{"verification disabled", func(c *config.Channel) { c.TLS.InsecureSkipVerify = true }, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ch := webhookChannel(srv.URL)
			tt.configure(&ch)
			err := newWebhook(t, ch).Send(context.Background(), nil)
			if (err == nil) != tt.ok {
				t.Errorf("err = %v, want success %v", err, tt.ok)
			}
		})
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

// R7: a 3xx is a failure even if listed as a success code.
func TestRedirectIsNeverASuccess(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", "/elsewhere")
		w.WriteHeader(http.StatusFound)
	}))
	defer srv.Close()
	ch := webhookChannel(srv.URL)
	ch.SuccessStatusCodes = []int{http.StatusFound}
	if err := newWebhook(t, ch).Send(context.Background(), nil); err == nil {
		t.Fatal("redirect counted as delivered")
	}
}

// Full review 2026-10-28 F7: deliveries ignore HTTP_PROXY and HTTPS_PROXY,
// as the supervisor's HTTP checks do (D-080 (4), D-092): a variable in
// sentineld's environment must not route a channel's headers elsewhere.
func TestWebhookIgnoresProxyEnvironment(t *testing.T) {
	w := newWebhook(t, webhookChannel("https://hooks.example.org/x"))
	tr, ok := w.client.Transport.(*http.Transport)
	if !ok || tr.Proxy != nil {
		t.Fatalf("transport %T with a proxy function: the proxy environment is honoured", w.client.Transport)
	}
}
