// Package routing turns a public model alias into the ordered candidates of one request:
// the primary model first, then its fallback (ADR-003, spec §6.1, §6.5).
//
// The routing mode of spec §6.5 is the alias in use: a local model alias, a cloud model
// alias, or a rule alias that picks its local or its cloud model by the request's length.
// The data policy then removes the candidates it does not allow.
package routing

import (
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// ErrNotAllowed means the policy left no candidate for the alias.
var ErrNotAllowed = errors.New("no model of this alias is allowed by the data policy")

// Router turns an alias into the ordered candidates of one request (ADR-003, spec §6.1).
// It is read-only after New, so it is safe for concurrent use.
type Router struct {
	reg            *provider.Registry
	cat            catalog.Catalog
	thresholdChars int
}

// New returns the router of the catalog's models (reg) and rules. thresholdChars is
// GATEWAY_ROUTING_THRESHOLD_CHARS.
func New(cat catalog.Catalog, reg *provider.Registry, thresholdChars int) *Router {
	return &Router{reg: reg, cat: cat, thresholdChars: thresholdChars}
}

// ThresholdChars is the rule threshold: a request whose message text is longer goes to a
// rule's cloud model first.
func (r *Router) ThresholdChars() int { return r.thresholdChars }

// Candidates returns the routes a request for alias may use, primary first, at most two,
// after the policy. A model alias gives [entry, its fallback]; a rule alias gives
// [cloud, local] when MessageChars(messages) > threshold, else [local, cloud]. Candidates
// the policy does not allow are removed, order kept. An unknown alias wraps
// provider.ErrUnknownModel; no candidate left is ErrNotAllowed.
func (r *Router) Candidates(alias string, messages []provider.Message, p catalog.Policy) ([]provider.Route, error) {
	var aliases []string
	if e, ok := r.cat.Lookup(alias); ok {
		aliases = []string{e.Alias}
		if e.Fallback != "" {
			aliases = append(aliases, e.Fallback)
		}
	} else if rule, ok := r.cat.LookupRule(alias); ok {
		if MessageChars(messages) > r.thresholdChars {
			aliases = []string{rule.Cloud, rule.Local}
		} else {
			aliases = []string{rule.Local, rule.Cloud}
		}
	} else {
		return nil, fmt.Errorf("%w: %q", provider.ErrUnknownModel, alias)
	}

	routes := make([]provider.Route, 0, len(aliases))
	for _, a := range aliases {
		// The catalog validation makes every fallback and rule target a model entry, and the
		// registry has a route for each model entry.
		rt, err := r.reg.Resolve(a)
		if err != nil {
			return nil, fmt.Errorf("routing %q: %w", alias, err)
		}
		if p.Allows(rt.Entry) {
			routes = append(routes, rt)
		}
	}
	if len(routes) == 0 {
		return nil, fmt.Errorf("%w: %q", ErrNotAllowed, alias)
	}
	return routes, nil
}

// MessageChars is the length of the request's text: the Unicode code points of every
// message's Content and Name.
func MessageChars(messages []provider.Message) int {
	n := 0
	for _, m := range messages {
		n += utf8.RuneCountInString(m.Content) + utf8.RuneCountInString(m.Name)
	}
	return n
}
