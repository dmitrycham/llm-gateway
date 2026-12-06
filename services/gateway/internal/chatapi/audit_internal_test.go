package chatapi

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"testing"
	"unicode/utf8"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/catalog"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

func sha(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// promptHash is the SHA-256 of a fixed JSON form of the messages: equal input gives the
// same hash, any change of role, content, name or message order gives another, and an
// empty name is left out of the form.
func TestPromptHash(t *testing.T) {
	base := []provider.Message{
		{Role: provider.RoleSystem, Content: "be brief"},
		{Role: provider.RoleUser, Content: "hi", Name: "bob"},
	}

	t.Run("stable and 32 bytes", func(t *testing.T) {
		a := promptHash(base)
		b := promptHash([]provider.Message{
			{Role: provider.RoleSystem, Content: "be brief"},
			{Role: provider.RoleUser, Content: "hi", Name: "bob"},
		})
		if len(a) != sha256.Size {
			t.Fatalf("len = %d, want %d", len(a), sha256.Size)
		}
		if !bytes.Equal(a, b) || !bytes.Equal(a, promptHash(base)) {
			t.Errorf("hashes of equal messages differ: %x, %x", a, b)
		}
	})

	t.Run("fixed form", func(t *testing.T) {
		cases := map[string]struct {
			msgs []provider.Message
			json string
		}{
			"empty name left out": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "hi"}},
				json: `[{"role":"user","content":"hi"}]`,
			},
			"name kept": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "hi", Name: "bob"}},
				json: `[{"role":"user","content":"hi","name":"bob"}]`,
			},
			"empty content kept": {
				msgs: []provider.Message{{Role: provider.RoleAssistant}},
				json: `[{"role":"assistant","content":""}]`,
			},
			"no messages": {msgs: nil, json: `[]`},
			"two messages": {
				msgs: base,
				json: `[{"role":"system","content":"be brief"},{"role":"user","content":"hi","name":"bob"}]`,
			},
			// The encoding of encoding/json today: <, > and & escaped as \u003c, \u003e and
			// \u0026; non-ASCII as raw UTF-8; U+2028 and U+2029 escaped; control characters
			// as \n, \t or \u00XX; invalid UTF-8 as the raw U+FFFD rune (not the \ufffd
			// escape); / not escaped. A change to any of them changes every stored hash of
			// such a prompt.
			"HTML characters escaped": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "<b>a & b</b>", Name: "<x>"}},
				json: `[{"role":"user","content":"\u003cb\u003ea \u0026 b\u003c/b\u003e","name":"\u003cx\u003e"}]`,
			},
			"non-ASCII kept as UTF-8": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "café 日本", Name: "é"}},
				json: `[{"role":"user","content":"café 日本","name":"é"}]`,
			},
			"line and paragraph separators escaped": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "a\u2028b\u2029c"}},
				json: `[{"role":"user","content":"a\u2028b\u2029c"}]`,
			},
			"control characters, quote and backslash": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "a\nb\tc\x01\"\\"}},
				json: `[{"role":"user","content":"a\nb\tc\u0001\"\\"}]`,
			},
			"invalid UTF-8 replaced": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "a\xffb"}},
				json: `[{"role":"user","content":"a` + string(utf8.RuneError) + `b"}]`,
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				if got, want := promptHash(tc.msgs), sha(tc.json); !bytes.Equal(got, want) {
					t.Errorf("promptHash = %x, want SHA-256 of %s = %x", got, tc.json, want)
				}
			})
		}
	})

	// SHA-256 values computed outside Go from the UTF-8 bytes of the JSON form, so they
	// also pin the hash function and the byte form.
	t.Run("hex vectors", func(t *testing.T) {
		cases := map[string]struct {
			msgs []provider.Message
			hex  string
		}{
			// [{"role":"system","content":"be brief"},{"role":"user","content":"hi","name":"bob"}]
			"two messages": {msgs: base, hex: "6b853f828087c75fa513eff652fc854d554fd2ab205c7cf5747a660c3f6d7868"},
			// [{"role":"user","content":"\u003cb\u003e \u0026 é 日本 \u2028\u2029","name":"\u003cé\u003e"}]
			"HTML, non-ASCII and separators": {
				msgs: []provider.Message{{Role: provider.RoleUser, Content: "<b> & é 日本 \u2028\u2029", Name: "<é>"}},
				hex:  "2ff7627a1449b045e747b36da12251d1b00dafa985412852e958174eb2f518f3",
			},
		}
		for name, tc := range cases {
			t.Run(name, func(t *testing.T) {
				if got := hex.EncodeToString(promptHash(tc.msgs)); got != tc.hex {
					t.Errorf("promptHash = %s, want %s", got, tc.hex)
				}
			})
		}
	})

	t.Run("changes with the input", func(t *testing.T) {
		with := func(i int, change func(m *provider.Message)) []provider.Message {
			msgs := append([]provider.Message(nil), base...)
			change(&msgs[i])
			return msgs
		}
		cases := map[string][]provider.Message{
			"role":                with(1, func(m *provider.Message) { m.Role = provider.RoleAssistant }),
			"content":             with(1, func(m *provider.Message) { m.Content = "hi!" }),
			"content case":        with(0, func(m *provider.Message) { m.Content = "Be brief" }),
			"name":                with(1, func(m *provider.Message) { m.Name = "alice" }),
			"name removed":        with(1, func(m *provider.Message) { m.Name = "" }),
			"name added":          with(0, func(m *provider.Message) { m.Name = "sys" }),
			"text moved to name":  with(1, func(m *provider.Message) { m.Content, m.Name = "bob", "hi" }),
			"order":               {base[1], base[0]},
			"one message dropped": base[:1],
			"messages merged":     {{Role: provider.RoleSystem, Content: "be briefhi"}},
			// Escaped, so it cannot pass for base's second message with its name.
			"name smuggled in content": with(1, func(m *provider.Message) { m.Content, m.Name = `hi","name":"bob`, "" }),
			"duplicated message":       append(append([]provider.Message(nil), base...), base[1]),
			"content of whitespace":    with(1, func(m *provider.Message) { m.Content = "hi " }),
		}
		h := promptHash(base)
		seen := map[string]string{string(h): "base"}
		for name, msgs := range cases {
			t.Run(name, func(t *testing.T) {
				got := promptHash(msgs)
				if prev, ok := seen[string(got)]; ok {
					t.Errorf("hash of %+v equals the hash of %s", msgs, prev)
				}
				seen[string(got)] = name
			})
		}
	})

	t.Run("does not modify the messages", func(t *testing.T) {
		msgs := append([]provider.Message(nil), base...)
		promptHash(msgs)
		if msgs[0] != base[0] || msgs[1] != base[1] {
			t.Errorf("messages = %+v, want %+v", msgs, base)
		}
	})
}

// locality spells out the catalog's empty default.
func TestLocality(t *testing.T) {
	cases := map[string]string{"": catalog.LocalityLocal, catalog.LocalityLocal: catalog.LocalityLocal, catalog.LocalityCloud: catalog.LocalityCloud}
	for in, want := range cases {
		if got := locality(catalog.Entry{Locality: in}); got != want {
			t.Errorf("locality(%q) = %q, want %q", in, got, want)
		}
	}
}

// auditPIIMode records the mode the handler enforces: a valid mode as it is, and anything
// else as redact, which applyPIIPolicy applies to a mode it does not know.
func TestAuditPIIMode(t *testing.T) {
	cases := map[pii.Mode]pii.Mode{
		pii.ModeOff:    pii.ModeOff,
		pii.ModeRedact: pii.ModeRedact,
		pii.ModeBlock:  pii.ModeBlock,
		"":             pii.ModeRedact,
		"strict":       pii.ModeRedact,
		"OFF":          pii.ModeRedact,
		"Block":        pii.ModeRedact,
	}
	for in, want := range cases {
		t.Run(fmt.Sprintf("%q", in), func(t *testing.T) {
			got := auditPIIMode(in)
			if got != want {
				t.Errorf("auditPIIMode(%q) = %q, want %q", in, got, want)
			}
			// Whatever the input, the result passes the pii_mode CHECK.
			if _, err := pii.ParseMode(string(got)); err != nil {
				t.Errorf("auditPIIMode(%q) = %q, which the pii_mode CHECK rejects", in, got)
			}
		})
	}
}
