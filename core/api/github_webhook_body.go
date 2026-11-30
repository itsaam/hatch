package main

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/go-chi/chi/v5/middleware"
)

const (
	maxWebhookBodyReaders  = 16
	webhookBodyReadTimeout = 8 * time.Second
)

func rejectUnreadWebhook(w http.ResponseWriter, r *http.Request, status int, message string) {
	if r.ProtoMajor == 1 {
		// net/http may drain part of a body while closing an HTTP/1 request.
		// Bound teardown as well as the handler's explicit reads.
		_ = http.NewResponseController(w).SetReadDeadline(time.Now())
		w.Header().Set("Connection", "close")
	}
	http.Error(w, message, status)
}

func readVerifiedWebhookBody(w http.ResponseWriter, r *http.Request, secret []byte, slots chan struct{}) ([]byte, bool) {
	signature := parseWebhookSignature(r.Header.Get(signatureHeader))
	if len(secret) == 0 || signature == nil {
		rejectUnreadWebhook(w, r, http.StatusUnauthorized, "invalid signature")
		return nil, false
	}
	if r.ContentLength > maxWebhookBody {
		rejectUnreadWebhook(w, r, http.StatusRequestEntityTooLarge, "body too large")
		return nil, false
	}
	select {
	case slots <- struct{}{}:
		defer func() { <-slots }()
	default:
		rejectUnreadWebhook(w, r, http.StatusServiceUnavailable, "webhook ingestion busy")
		return nil, false
	}

	controller := http.NewResponseController(w)
	deadline := time.Now().Add(webhookBodyReadTimeout)
	if requestDeadline, ok := r.Context().Deadline(); ok && requestDeadline.Before(deadline) {
		deadline = requestDeadline
	}
	deadlineErr := controller.SetReadDeadline(deadline)
	if deadlineErr != nil && !errors.Is(deadlineErr, http.ErrNotSupported) {
		rejectUnreadWebhook(w, r, http.StatusServiceUnavailable, "could not limit webhook read")
		return nil, false
	}
	body, err := io.ReadAll(maxRequestBody(w, r.Body, maxWebhookBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		var timeout net.Error
		switch {
		case errors.As(err, &tooLarge):
			rejectUnreadWebhook(w, r, http.StatusRequestEntityTooLarge, "body too large")
		case errors.As(err, &timeout) && timeout.Timeout():
			rejectUnreadWebhook(w, r, http.StatusRequestTimeout, "webhook read timed out")
		default:
			rejectUnreadWebhook(w, r, http.StatusBadRequest, "could not read webhook")
		}
		return nil, false
	}
	if deadlineErr == nil {
		// Reuse the connection only after the entire body has been read.
		_ = controller.SetReadDeadline(time.Time{})
	}
	if !verifySignature(secret, signature, body) {
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return nil, false
	}
	return body, true
}

func githubWebhookSourceMiddleware(setting string) (func(http.Handler) http.Handler, error) {
	if strings.TrimSpace(setting) == "" {
		return func(next http.Handler) http.Handler { return next }, nil
	}
	var allowed []netip.Prefix
	for _, value := range strings.Split(setting, ",") {
		prefix, err := netip.ParsePrefix(strings.TrimSpace(value))
		if err != nil {
			return nil, fmt.Errorf("invalid HATCH_GITHUB_WEBHOOK_CIDRS entry %q: %w", value, err)
		}
		allowed = append(allowed, prefix)
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			addr, err := netip.ParseAddr(middleware.GetClientIP(r.Context()))
			if err == nil {
				addr = addr.Unmap().WithZone("")
				for _, prefix := range allowed {
					if prefix.Contains(addr) {
						next.ServeHTTP(w, r)
						return
					}
				}
			}
			rejectUnreadWebhook(w, r, http.StatusForbidden, "webhook source not allowed")
		})
	}, nil
}

func parseWebhookSignature(header string) []byte {
	digest, ok := strings.CutPrefix(header, "sha256=")
	if !ok || len(digest) != 2*sha256.Size {
		return nil
	}
	raw, err := hex.DecodeString(digest)
	if err != nil {
		return nil
	}
	return raw
}

func verifySignature(secret []byte, got []byte, body []byte) bool {
	if len(secret) == 0 {
		return false
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}
