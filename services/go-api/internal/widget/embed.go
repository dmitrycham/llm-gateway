package widget

import (
	"context"
	"crypto/sha256"
	_ "embed" // for the files of the page
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"regexp"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/dmitrycham/llm-gateway/services/go-api/internal/apierror"
	"github.com/dmitrycham/llm-gateway/services/go-api/internal/store"
)

// Markers in widget.html. Each is the whole content of its element.
const (
	stylesMarker = "{{styles}}"
	scriptMarker = "{{script}}"
)

var (
	//go:embed page/widget.html
	pageHTML string
	//go:embed page/widget.css
	pageStyles string
	//go:embed page/widget.js
	pageScript string

	// pageDocument is the same for every site: no value of a request or of the database is ever
	// written into it. Not html/template: the content is ours, and escaping would change the
	// bytes that pagePolicy hashes.
	pageDocument = strings.NewReplacer(stylesMarker, pageStyles, scriptMarker, pageScript).Replace(pageHTML)

	// pagePolicy is the Content-Security-Policy without the value of frame-ancestors. The hashes
	// allow exactly our inline script and styles.
	pagePolicy = "default-src 'none'; script-src " + cspHash(pageScript) +
		"; style-src " + cspHash(pageStyles) +
		"; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors "
)

// originPattern is an http(s) origin with a lowercase host name or IPv4 address and an optional
// port. Everything that could end the directive or widen it (spaces, quotes, ";", ",", "*") does
// not match. Without the flag m, $ is only the end of the text, so a trailing newline does not
// match either.
var originPattern = regexp.MustCompile(
	`^https?://[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*(:[0-9]{1,5})?$`)

func cspHash(content string) string {
	sum := sha256.Sum256([]byte(content))
	return "'sha256-" + base64.StdEncoding.EncodeToString(sum[:]) + "'"
}

// embed serves the page of the widget. The browser shows it only on the allowed origins of the
// site (ADR-006).
func (h *Handler) embed(w http.ResponseWriter, r *http.Request) {
	switch {
	case h.store == nil:
		apierror.Write(w, r, notConfigured(dependencyPostgres))
		return
	case h.ai == nil:
		apierror.Write(w, r, notConfigured(dependencyAIService))
		return
	}
	siteKey := chi.URLParam(r, "site_key")
	if !siteKeyPattern.MatchString(siteKey) {
		// Not 400: the contract of this route has none.
		apierror.Write(w, r, notFound())
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), storeTimeout)
	defer cancel()
	allowed, err := h.store.AllowedOrigins(ctx, siteKey)
	if errors.Is(err, store.ErrSiteNotFound) {
		apierror.Write(w, r, notFound())
		return
	}
	if err != nil {
		apierror.Write(w, r, h.databaseError(r.Context(), err))
		return
	}

	ancestors, ignored := frameAncestors(allowed)
	if ignored > 0 {
		h.logger.WarnContext(r.Context(), "invalid allowed origins ignored",
			"site_key", siteKey, "ignored", ignored)
	}
	header := w.Header()
	header.Set("Content-Type", "text/html; charset=utf-8")
	// A changed list of origins applies to the next load. No X-Frame-Options: it cannot list
	// origins and would block the allowed sites.
	header.Set("Cache-Control", "no-cache")
	header.Set("X-Content-Type-Options", "nosniff")
	header.Set("Content-Security-Policy", pagePolicy+ancestors)
	// An error here means that the client is gone.
	_, _ = io.WriteString(w, pageDocument)
}

// frameAncestors returns the value of the directive, and how many entries are not a valid origin
// and are left out.
func frameAncestors(allowed []string) (value string, ignored int) {
	valid := make([]string, 0, len(allowed))
	for _, origin := range allowed {
		if originPattern.MatchString(origin) {
			valid = append(valid, origin)
		}
	}
	ignored = len(allowed) - len(valid)
	if len(valid) == 0 {
		return "'none'", ignored
	}
	return strings.Join(valid, " "), ignored
}
