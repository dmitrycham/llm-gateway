package adminauth

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/token"
)

const (
	cookieName = "admin_session"
	csrfHeader = "X-CSRF-Token"
	// csrfContext separates the CSRF token from any other value derived from the cookie later.
	csrfContext = "admin-csrf-v1"
	// ipv6SiteBits is the part of an IPv6 address that one client cannot change freely.
	ipv6SiteBits = 64
)

type contextKey struct{}

// current is the session of a request with the CSRF token that its changes need.
type current struct {
	session   store.AdminSession
	csrfToken string
}

func currentFromContext(ctx context.Context) (current, bool) {
	c, ok := ctx.Value(contextKey{}).(current)
	return c, ok
}

// SessionFromContext returns the session that RequireSession has found.
func SessionFromContext(ctx context.Context) (store.AdminSession, bool) {
	c, ok := currentFromContext(ctx)
	return c.session, ok
}

// RequireSession passes only requests with the cookie of a live session, and puts the session
// into the context.
func (h *Handler) RequireSession(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if h.store == nil {
			// Without the database no cookie can be checked.
			apierror.Write(w, r, notConfigured())
			return
		}
		cookies := r.CookiesNamed(cookieName)
		if len(cookies) != 1 || cookies[0].Value == "" {
			apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
			return
		}
		sessionToken := cookies[0].Value
		session, err := h.findSession(r.Context(), sessionToken)
		switch {
		case errors.Is(err, store.ErrAdminSessionNotFound):
			apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeUnauthenticated))
			return
		case err != nil:
			apierror.Write(w, r, h.databaseError(r.Context(), err))
			return
		case session.Expired:
			apierror.Write(w, r, apierror.AdminUnauthenticated(apierror.CodeSessionExpired))
			return
		}
		ctx := context.WithValue(r.Context(), contextKey{},
			current{session: session, csrfToken: csrfToken(sessionToken)})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) findSession(ctx context.Context, sessionToken string) (store.AdminSession, error) {
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	return h.store.AdminSessionByTokenHash(ctx, token.Hash(sessionToken)) //nolint:wrapcheck // the store has wrapped it
}

// RequireCSRF passes a changing request only from an allowed origin and with the CSRF token of its
// session. It has to run after RequireSession: without a session it refuses every change.
func (h *Handler) RequireCSRF(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		if !h.originAllowed(r) {
			apierror.Write(w, r, originNotAllowed())
			return
		}
		c, ok := currentFromContext(r.Context())
		tokens := r.Header.Values(csrfHeader)
		if !ok || len(tokens) != 1 || !hmac.Equal([]byte(tokens[0]), []byte(c.csrfToken)) {
			apierror.Write(w, r, apierror.New(http.StatusForbidden, apierror.CodeCSRFFailed, false))
			return
		}
		next.ServeHTTP(w, r)
	})
}

// csrfToken derives the CSRF token from the cookie value, so every answer for a session gives the
// same one and nothing has to be stored. It does not reveal the cookie, which scripts cannot read.
func csrfToken(sessionToken string) string {
	mac := hmac.New(sha256.New, []byte(sessionToken))
	mac.Write([]byte(csrfContext))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// sessionCookie is the session cookie; a negative maxAge expires it. It has no Domain, so
// subdomains do not get it.
func sessionCookie(value string, maxAge int) *http.Cookie {
	return &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   true,
		SameSite: http.SameSiteLaxMode,
	}
}

func originNotAllowed() apierror.Error {
	return apierror.New(http.StatusForbidden, apierror.CodeOriginNotAllowed, false)
}

// originAllowed reports whether the request comes from the admin UI or from our own origin. A
// request without Origin passes: it is not from a browser.
func (h *Handler) originAllowed(r *http.Request) bool {
	origins := r.Header.Values("Origin")
	if len(origins) == 0 {
		return true
	}
	if len(origins) != 1 {
		return false
	}
	if h.cfg.AdminUIOrigin != "" && origins[0] == h.cfg.AdminUIOrigin {
		return true
	}
	// Only the host is compared, not the scheme with ours: TLS ends at a proxy. A path or anything
	// else after the host makes it differ, and "null" has no scheme.
	scheme, host, ok := strings.Cut(origins[0], "://")
	return ok && (scheme == "http" || scheme == "https") && host != "" && strings.EqualFold(host, r.Host)
}

// clientIP is the key of the limit per client. X-Forwarded-For is ignored, because any client can
// send it and there are no trusted proxies yet.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return host
	}
	addr = addr.Unmap()
	if addr.Is4() {
		return addr.String()
	}
	// One client usually has a whole /64.
	prefix, err := addr.Prefix(ipv6SiteBits)
	if err != nil {
		return host
	}
	return prefix.String()
}
