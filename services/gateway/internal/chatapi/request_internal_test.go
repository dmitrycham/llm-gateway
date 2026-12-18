package chatapi

import (
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

func TestExactInt(t *testing.T) {
	cases := []struct {
		in   string
		want int64
		ok   bool
	}{
		{"7", 7, true},
		{"-3", -3, true},
		{"0", 0, true},
		{"-0", 0, true},
		{"0.0", 0, true},
		{"-0.0e-5", 0, true},
		{"1.0", 1, true},
		{"1.000", 1, true},
		{"1e3", 1000, true},
		{"1E3", 1000, true},
		{"1e+3", 1000, true},
		{"1e0", 1, true},
		{"10e-1", 1, true},
		{"100e-2", 1, true},
		{"1.5e1", 15, true},
		{"-2.5e1", -25, true},
		{"120", 120, true},
		{"1e18", 1e18, true},
		{"9223372036854775807", math.MaxInt64, true},
		{"-9223372036854775808", math.MinInt64, true},
		{"922337203685477580.7e1", math.MaxInt64, true},
		{"9007199254740993.0", 9007199254740993, true},
		{"0.00000000000000000001e20", 1, true},
		// Zero is an integer whatever its exponent, even one beyond the bound.
		{"0e999999999", 0, true},
		{"0e3000000", 0, true},
		{"-0e-99999999", 0, true},
		{"0.000e3000000", 0, true},
		{"0e2097152", 0, true},

		{"1.5", 0, false},
		{"1.0000000000000001", 0, false},
		{"1e-1", 0, false},
		{"15e-1", 0, false},
		{"9223372036854775808", 0, false},
		{"-9223372036854775809", 0, false},
		{"1e19", 0, false},
		{"10000000000000000000", 0, false},
		{"1e999999999", 0, false},
		{"1e99999999999999999999", 0, false},
		{"1e-99999999999999999999", 0, false},
		{"1e" + strings.Repeat("9", 7), 0, false},
		{"1e3000000", 0, false},
		{"1e-3000000", 0, false},
		{"1e2097152", 0, false},
		{"1e2097153", 0, false},
		{"10e-2097153", 0, false},
		// A zero is accepted whatever the size of its exponent, but the exponent must
		// still be well formed.
		{"0e99999999999999999999", 0, true},
		{"0e-99999999999999999999", 0, true},
		{"0e+99999999999999999999", 0, true},
		{"0.0E99999999999999999999", 0, true},
		{"0e", 0, false},
		{"0e+", 0, false},
		{"0e-", 0, false},
		{"0ex", 0, false},
		{"0e+-1", 0, false},
		{"0e1.0", 0, false},
		{"0e1e1", 0, false},
		{"0e 1", 0, false},
		{"1e+-1", 0, false},
		{`"5"`, 0, false},
		{"true", 0, false},
		{"null", 0, false},
		{".5", 0, false},
		{"-.5", 0, false},
		{"", 0, false},
		{"-", 0, false},
		{"1e", 0, false},
		{"1e+", 0, false},
		{"+1", 0, false},
		{"--1", 0, false},
		{"1x", 0, false},
		{"0x10", 0, false},
		{"1e3.0", 0, false},
		{"1_000", 0, false},
		{"١", 0, false}, // a non-ASCII digit
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			got, ok := exactInt(tc.in)
			if ok != tc.ok || (ok && got != tc.want) {
				t.Errorf("exactInt(%q) = %d, %v; want %d, %v", tc.in, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestMapError(t *testing.T) {
	cases := map[string]struct {
		pe          provider.Error
		deadlineHit bool
		status      int
		code        provider.Class
		retryable   bool
		retryAfter  time.Duration
	}{
		"429 at the deadline": {
			pe: provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, NotSent: true, Status: 429, RetryAfter: 2 * time.Second,
			},
			deadlineHit: true,
			status:      http.StatusTooManyRequests, code: provider.ClassRateLimited, retryable: true,
			retryAfter: 2 * time.Second,
		},
		"final 500 at the deadline": {
			pe:          provider.Error{Class: provider.ClassProviderError, Status: 500},
			deadlineHit: true,
			status:      http.StatusBadGateway, code: provider.ClassProviderError,
		},
		"retryable 503 at the deadline": {
			pe:          provider.Error{Class: provider.ClassProviderError, Retryable: true, Status: 503},
			deadlineHit: true,
			status:      http.StatusServiceUnavailable, code: provider.ClassProviderUnavailable,
		},
		"unavailable without status at the deadline": {
			pe:          provider.Error{Class: provider.ClassProviderUnavailable, Retryable: true},
			deadlineHit: true,
			status:      http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"rate limit without status at the deadline": {
			pe:          provider.Error{Class: provider.ClassRateLimited, Retryable: true, RetryAfter: time.Second},
			deadlineHit: true,
			status:      http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"cancelled at the deadline": {
			pe:          provider.Error{Class: provider.ClassCancelled},
			deadlineHit: true,
			status:      http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"timeout, no deadline": {
			pe:     provider.Error{Class: provider.ClassTimeout, Retryable: true},
			status: http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"timeout with a status, no deadline": {
			pe:     provider.Error{Class: provider.ClassTimeout, Retryable: true, Status: 408, RetryAfter: time.Second},
			status: http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"timeout with a status at the deadline": {
			pe:          provider.Error{Class: provider.ClassTimeout, Status: 504},
			deadlineHit: true,
			status:      http.StatusGatewayTimeout, code: provider.ClassTimeout,
		},
		"429, no deadline": {
			pe:     provider.Error{Class: provider.ClassRateLimited, Retryable: true, NotSent: true, Status: 429},
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryable: true,
		},
		"429 after a sent attempt": {
			pe: provider.Error{
				Class: provider.ClassRateLimited, Retryable: true, Status: 429, RetryAfter: 2 * time.Second,
			},
			status: http.StatusTooManyRequests, code: provider.ClassRateLimited, retryable: false,
			retryAfter: 2 * time.Second,
		},
		"429 after a sent attempt at the deadline": {
			pe:          provider.Error{Class: provider.ClassRateLimited, Retryable: true, Status: 429},
			deadlineHit: true,
			status:      http.StatusTooManyRequests, code: provider.ClassRateLimited, retryable: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			pe := tc.pe
			m := mapError(&pe, tc.deadlineHit)
			if m.status != tc.status || m.code != tc.code || m.body.Retryable != tc.retryable || m.retryAfter != tc.retryAfter {
				t.Errorf("mapError = status %d, code %q, retryable %v, retryAfter %v; want %d, %q, %v, %v",
					m.status, m.code, m.body.Retryable, m.retryAfter, tc.status, tc.code, tc.retryable, tc.retryAfter)
			}
			if tc.status == http.StatusGatewayTimeout && m.body.Code != apierror.CodeTimeout {
				t.Errorf("body code = %q, want %q", m.body.Code, apierror.CodeTimeout)
			}
		})
	}
}
