package internalapi_test

import (
	"fmt"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/internalapi"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// fixedRouter gives each alias one fixed route, whatever the messages and the policy, for
// the tests that are not about routing.
type fixedRouter map[string]provider.Route

func (f fixedRouter) Candidates(alias string, _ []provider.Message, _ catalog.Policy) ([]provider.Route, error) {
	rt, ok := f[alias]
	if !ok {
		return nil, fmt.Errorf("%w: %q", provider.ErrUnknownModel, alias)
	}
	return []provider.Route{rt}, nil
}

// fixedChatConfig serves condense and generate on one route each.
func fixedChatConfig(condense, generate provider.Route, maxDeadline time.Duration) internalapi.ChatConfig {
	return internalapi.ChatConfig{
		Router:        fixedRouter{condense.Entry.Alias: condense, generate.Entry.Alias: generate},
		CondenseModel: condense.Entry.Alias,
		GenerateModel: generate.Entry.Alias,
		MaxDeadline:   maxDeadline,
	}
}
