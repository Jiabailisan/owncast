package utils

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestGetIPAddressFromRequestCombinesMultipleXFFHeadersAndFailsClosedOnInvalidHop(t *testing.T) {
	SetTrustedProxyPolicy(nil, false, false, true)
	t.Cleanup(ResetTrustedProxyPolicy)

	// RFC 9110: proxy appends real client IP in a second X-Forwarded-For line
	// while client forged the first line.
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "127.0.0.1:45678"
	req.Header.Add("X-Forwarded-For", "198.51.100.99")
	req.Header.Add("X-Forwarded-For", "203.0.113.42")
	if got := GetIPAddressFromRequest(req); got != "203.0.113.42" {
		t.Fatalf("multi-header XFF returned %q, want 203.0.113.42 (rightmost proxy-appended header)", got)
	}

	// Unparseable rightmost hop ("unknown") must fail closed to peer IP instead
	// of stepping left into a client-supplied address.
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	req2.RemoteAddr = "127.0.0.1:45678"
	req2.Header.Set("X-Forwarded-For", "198.51.100.99, unknown")
	if got := GetIPAddressFromRequest(req2); got != "127.0.0.1" {
		t.Fatalf("invalid trailing XFF hop returned %q, want peer fallback 127.0.0.1", got)
	}
}
