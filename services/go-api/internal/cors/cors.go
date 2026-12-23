// Package cors lets the admin UI, on its own origin, call the admin routes from a browser.
//
// Only the admin routes get CORS headers. The widget is same-origin with go-api (ADR-006), so its
// routes, /embed and /health need none.
//
// CORS is not access control: it only tells a browser which page may read an answer. The session,
// the CSRF token and the Origin check (package adminauth) protect the routes, with or without it.
package cors

import (
	"net/http"
	"strings"
)

// The headers that Middleware sets on the answer of a route. logging.Recoverer keeps them, so the
// admin UI can also read the 500 after a panic.
const (
	AllowOriginHeader      = "Access-Control-Allow-Origin"
	AllowCredentialsHeader = "Access-Control-Allow-Credentials"
	ExposeHeadersHeader    = "Access-Control-Expose-Headers"
	VaryHeader             = "Vary"
)

const (
	originHeader        = "Origin"
	requestMethodHeader = "Access-Control-Request-Method"

	// The answer to a preflight is the same for every path and does not depend on what the request
	// asks for: the browser compares the lists. They have to be complete, because "*" is not a
	// wildcard in a request with credentials.
	allowMethods = "GET, POST, PUT, DELETE"
	allowHeaders = "Content-Type, Idempotency-Key, X-CSRF-Token"
	// maxAge is how long a browser may keep the answer to a preflight, in seconds.
	maxAge = "600"

	exposeHeaders = "Retry-After, X-Request-ID"
)

// Middleware adds the CORS headers for origin to the admin routes and answers their preflights.
// Without an origin it returns next itself.
//
// It has to wrap the router, not run inside it: chi runs the middleware of a route only after the
// method has matched, so a preflight would be a 405.
func Middleware(origin string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if origin == "" {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !isAdminPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			h := w.Header()
			// Also without an Origin and for another one: a cache must not mix the answers.
			h.Add(VaryHeader, originHeader)
			origins := r.Header.Values(originHeader)
			if len(origins) != 1 || origins[0] != origin {
				next.ServeHTTP(w, r)
				return
			}
			// The configured value, never one from the request.
			h.Set(AllowOriginHeader, origin)
			h.Set(AllowCredentialsHeader, "true")
			if r.Method == http.MethodOptions && r.Header.Get(requestMethodHeader) != "" {
				h.Set("Access-Control-Allow-Methods", allowMethods)
				h.Set("Access-Control-Allow-Headers", allowHeaders)
				h.Set("Access-Control-Max-Age", maxAge)
				w.WriteHeader(http.StatusNoContent)
				return
			}
			h.Set(ExposeHeadersHeader, exposeHeaders)
			next.ServeHTTP(w, r)
		})
	}
}

func isAdminPath(path string) bool {
	return strings.HasPrefix(path, "/api/v1/auth/") || strings.HasPrefix(path, "/api/v1/workspaces/")
}
