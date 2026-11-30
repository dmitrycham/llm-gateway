package provider

import (
	"errors"
	"fmt"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
)

// ErrUnknownModel is returned by Registry.Resolve for an alias that is not in the
// catalog (gateway.yaml model_not_found).
var ErrUnknownModel = errors.New("unknown model")

// Route is a resolved alias: the catalog entry and the adapter that serves it.
type Route struct {
	Entry   catalog.Entry
	Adapter ChatProvider
}

// Registry maps public model aliases to adapters.
type Registry struct {
	cat    catalog.Catalog
	routes map[string]Route
}

// NewRegistry pairs every catalog entry with the adapter of its provider. A provider
// without an adapter is an error, so a bad config fails at startup, not on a request.
func NewRegistry(cat catalog.Catalog, adapters map[string]ChatProvider) (*Registry, error) {
	routes := make(map[string]Route, len(cat.Models))
	for _, e := range cat.Models {
		a, ok := adapters[e.Provider]
		if !ok || a == nil {
			return nil, fmt.Errorf("registry: no adapter for provider %q (model %q)", e.Provider, e.Alias)
		}
		routes[e.Alias] = Route{Entry: e, Adapter: a}
	}
	return &Registry{cat: cat, routes: routes}, nil
}

// Resolve returns the route for a public alias.
func (r *Registry) Resolve(alias string) (Route, error) {
	rt, ok := r.routes[alias]
	if !ok {
		return Route{}, fmt.Errorf("%w: %q", ErrUnknownModel, alias)
	}
	return rt, nil
}

// Aliases returns the public aliases in catalog order.
func (r *Registry) Aliases() []string { return r.cat.Aliases() }
