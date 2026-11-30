package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type webhookDeadlineRecorder struct {
	*httptest.ResponseRecorder
	deadlines []time.Time
}

func (r *webhookDeadlineRecorder) SetReadDeadline(at time.Time) error {
	r.deadlines = append(r.deadlines, at)
	return nil
}

func TestWebhookReadAdmissionAndDeadline(t *testing.T) {
	const payload = "{}"
	secret := []byte("testsecret")
	slots := make(chan struct{}, 1)
	slots <- struct{}{}
	unread := &bodyReadSentinel{}
	req := httptest.NewRequest(http.MethodPost, "/api/github/webhook", unread)
	req.Header.Set(signatureHeader, signBody(secret, []byte(payload)))
	rejected := &webhookDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	if _, ok := readVerifiedWebhookBody(rejected, req, secret, slots); ok || unread.read ||
		rejected.Code != http.StatusServiceUnavailable || rejected.Header().Get("Connection") != "close" {
		t.Fatalf("busy readers should reject the request before reading its body, got %d", rejected.Code)
	}
	if len(rejected.deadlines) != 1 || rejected.deadlines[0].IsZero() || rejected.deadlines[0].After(time.Now()) {
		t.Fatalf("closing an unread body should have an immediate deadline, got %v", rejected.deadlines)
	}
	<-slots

	req = httptest.NewRequest(http.MethodPost, "/api/github/webhook", strings.NewReader(payload))
	req.Header.Set(signatureHeader, signBody(secret, []byte(payload)))
	deadline := time.Now().Add(5 * time.Second)
	ctx, cancel := context.WithDeadline(t.Context(), deadline)
	defer cancel()
	rec := &webhookDeadlineRecorder{ResponseRecorder: httptest.NewRecorder()}
	body, ok := readVerifiedWebhookBody(rec, req.WithContext(ctx), secret, slots)
	if !ok || string(body) != payload || len(slots) != 0 {
		t.Fatalf("ordinary signed webhook should succeed and release its slot, got %d", rec.Code)
	}
	if len(rec.deadlines) != 2 || !rec.deadlines[0].Equal(deadline) || !rec.deadlines[1].IsZero() {
		t.Fatalf("unexpected request-body deadlines: %v", rec.deadlines)
	}
}

func TestWebhookSourceUsesTrustedClientAddress(t *testing.T) {
	sources, err := githubWebhookSourceMiddleware("203.0.113.0/24,2001:db8::/32")
	if err != nil {
		t.Fatal(err)
	}
	proxy, err := proxyClientIPMiddleware("192.0.2.10/32")
	if err != nil {
		t.Fatal(err)
	}
	handler := proxy(sources(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})))
	for _, tc := range []struct {
		name, remote, forwarded string
		status                  int
	}{
		{"direct", "[2001:db8::1]:1234", "", http.StatusNoContent},
		{"trusted proxy", "192.0.2.10:1234", "203.0.113.1", http.StatusNoContent},
		{"untrusted peer", "192.0.2.20:1234", "203.0.113.1", http.StatusForbidden},
		{"outside published ranges", "192.0.2.10:1234", "198.51.100.1", http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := &bodyReadSentinel{}
			req := httptest.NewRequest(http.MethodPost, "/api/github/webhook", body)
			req.RemoteAddr = tc.remote
			req.Header.Set("X-Forwarded-For", tc.forwarded)
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tc.status || body.read {
				t.Fatalf("webhook source status = %d; want %d without reading", rec.Code, tc.status)
			}
		})
	}
}
