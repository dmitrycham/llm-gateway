package pii_test

import (
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/pii"
	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// user is one user message with content s.
func user(s string) []provider.Message {
	return []provider.Message{{Role: provider.RoleUser, Content: s}}
}

// redactOne redacts a single user message and returns its new content and the counts.
func redactOne(t *testing.T, s string) (string, pii.Counts) {
	t.Helper()
	out, c := pii.Redact(user(s))
	if len(out) != 1 {
		t.Fatalf("Redact returned %d messages, want 1", len(out))
	}
	return out[0].Content, c
}

func wantCounts(t *testing.T, got, want pii.Counts) {
	t.Helper()
	if got == nil {
		t.Fatalf("counts = nil, want %v (Redact always returns a map)", want)
	}
	if !maps.Equal(got, want) {
		t.Errorf("counts = %v, want %v", got, want)
	}
}

// Every detector finds its values in running text and replaces them with a typed
// placeholder; the text around the value is kept.
func TestRedactTruePositives(t *testing.T) {
	cases := map[string]struct {
		in, want string
		typ      string
	}{
		"email":                 {"write to john.doe@example.com today", "write to [EMAIL_1] today", pii.TypeEmail},
		"email plus tag":        {"mail john+billing@example.com.", "mail [EMAIL_1].", pii.TypeEmail},
		"email subdomain":       {"a_b-c@mail.corp.example.co.uk", "[EMAIL_1]", pii.TypeEmail},
		"email upper case":      {"JOHN.DOE@EXAMPLE.COM", "[EMAIL_1]", pii.TypeEmail},
		"email with digits":     {"<u2026@x1.io>", "<[EMAIL_1]>", pii.TypeEmail},
		"phone +7":              {"call +7 912 345-67-89 now", "call [PHONE_1] now", pii.TypePhone},
		"phone +44":             {"tel: +44 20 7946 0958", "tel: [PHONE_1]", pii.TypePhone},
		"phone compact +":       {"+79123456789", "[PHONE_1]", pii.TypePhone},
		"phone +1 parentheses":  {"+1 (555) 123-4567.", "[PHONE_1].", pii.TypePhone},
		"phone parenthesized":   {"call (912) 345-67-89", "call [PHONE_1]", pii.TypePhone},
		"phone 8 (912)":         {"call 8 (912) 345-67-89, ok", "call [PHONE_1], ok", pii.TypePhone},
		"visa spaced":           {"card 4111 1111 1111 1111 ok", "card [CARD_1] ok", pii.TypeCard},
		"visa compact":          {"4111111111111111", "[CARD_1]", pii.TypeCard},
		"mastercard dashed":     {"pay with 5500-0000-0000-0004.", "pay with [CARD_1].", pii.TypeCard},
		"amex":                  {"amex 378282246310005", "amex [CARD_1]", pii.TypeCard},
		"amex grouped":          {"amex 3782 822463 10005", "amex [CARD_1]", pii.TypeCard},
		"card after colon":      {"card:4111111111111111;", "card:[CARD_1];", pii.TypeCard},
		"iban DE spaced":        {"IBAN DE89 3704 0044 0532 0130 00 please", "IBAN [IBAN_1] please", pii.TypeIBAN},
		"iban GB compact":       {"to GB82WEST12345698765432.", "to [IBAN_1].", pii.TypeIBAN},
		"iban FR with letter":   {"FR14 2004 1010 0505 0001 3M02 606", "[IBAN_1]", pii.TypeIBAN},
		"iban DE compact":       {"(DE89370400440532013000)", "([IBAN_1])", pii.TypeIBAN},
		"iban BE full groups":   {"BE68 5390 0754 7034", "[IBAN_1]", pii.TypeIBAN},
		"value next to unicode": {"почта:ivan@example.ru,карта 4111111111111111", "почта:[EMAIL_1],карта [CARD_1]", ""},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			if tc.typ != "" {
				wantCounts(t, c, pii.Counts{tc.typ: 1})
			} else if c.Total() != 2 {
				t.Errorf("counts = %v, want two values", c)
			}
		})
	}
}

// Order numbers, dates, times, versions and other digit runs are not personal data and
// must reach the model unchanged.
func TestRedactFalsePositives(t *testing.T) {
	for _, s := range []string{
		"#123456789012",
		"order ORD-2026-000123 shipped",
		"2026-12-05",
		"05.12.2026",
		"on 2026-12-05 at 10:30",
		"10:30",
		"v1.2.3",
		"release v10.20.30-rc.1",
		"42",
		"12345",
		"1234567",
		"89123456789",     // a bare digit run is never a phone
		"8 912 345 67 89", // nor is a national number without parentheses
		"ticket 123-456-789",
		"price 1 234 567.89",
		"4111111111111112",                     // Luhn fails
		"4111 1111 1111 1112",                  // Luhn fails, spaced
		"411111111111",                         // 12 digits: too short for a card
		"41111111111111111111",                 // 20 digits: too long for a card
		"DE89370400440532013001",               // IBAN mod-97 fails
		"DE89 3704 0044 0532 0130 02",          // IBAN mod-97 fails, spaced (and the digits fail Luhn)
		"DE8937040044",                         // too short for an IBAN
		"DE89 3704",                            // too short for an IBAN
		"GB82WEST1234569876543212345678901234", // too long for an IBAN
		"ISO8601 and UTF8 and SHA256",
		"user@localhost",         // no top-level domain
		"UTC+3 2026-12-05",       // '+' right after a letter is not a phone
		"items (10) 20 30 40 50", // a 2-digit area code is not a phone
		"@handle and a@b",
		"",
	} {
		t.Run(s, func(t *testing.T) {
			got, c := redactOne(t, s)
			if got != s {
				t.Errorf("Redact(%q) = %q, want it unchanged", s, got)
			}
			wantCounts(t, c, pii.Counts{})
		})
	}
}

// A greedy match that fails validation is cut back to the longest valid prefix that
// ends at a separator; the rest stays in the text.
func TestRedactTrimsToValidPrefix(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
	}{
		"card then year": {
			"4111 1111 1111 1111 2026", "[CARD_1] 2026", pii.Counts{pii.TypeCard: 1},
		},
		"card then short group": {
			"4111 1111 1111 1111 27", "[CARD_1] 27", pii.Counts{pii.TypeCard: 1},
		},
		"dashed card then number": {
			"5500-0000-0000-0004-12", "[CARD_1]-12", pii.Counts{pii.TypeCard: 1},
		},
		"spaced IBAN then upper-case word": {
			"BE68 5390 0754 7034 CASH", "[IBAN_1] CASH", pii.Counts{pii.TypeIBAN: 1},
		},
		"spaced IBAN then short upper-case word": {
			"BE68 5390 0754 7034 OK", "[IBAN_1] OK", pii.Counts{pii.TypeIBAN: 1},
		},
		// 20 digits are too many; the longest prefix with at most 15 is the phone itself.
		"phone then years": {
			"+44 20 7946 0958 2026 2026", "[PHONE_1] 2026 2026", pii.Counts{pii.TypePhone: 1},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
		})
	}
}

// One value gets one placeholder, however it is spelled; each new value gets the next
// number of its type, counted across all messages. Counts are occurrences.
func TestRedactPlaceholders(t *testing.T) {
	cases := map[string]struct {
		in     []provider.Message
		want   []string // Content of each message
		counts pii.Counts
	}{
		"same email twice": {
			in:     user("a@example.com and again a@example.com"),
			want:   []string{"[EMAIL_1] and again [EMAIL_1]"},
			counts: pii.Counts{pii.TypeEmail: 2},
		},
		"email in another case": {
			in:     user("Bob@Example.com, bob@example.COM"),
			want:   []string{"[EMAIL_1], [EMAIL_1]"},
			counts: pii.Counts{pii.TypeEmail: 2},
		},
		"card in three spellings": {
			in:     user("4111 1111 1111 1111 / 4111-1111-1111-1111 / 4111111111111111"),
			want:   []string{"[CARD_1] / [CARD_1] / [CARD_1]"},
			counts: pii.Counts{pii.TypeCard: 3},
		},
		"IBAN spaced and compact": {
			in:     user("DE89 3704 0044 0532 0130 00 = DE89370400440532013000"),
			want:   []string{"[IBAN_1] = [IBAN_1]"},
			counts: pii.Counts{pii.TypeIBAN: 2},
		},
		"phone in two spellings": {
			in:     user("+7 912 345-67-89 or +7 (912) 3456789"),
			want:   []string{"[PHONE_1] or [PHONE_1]"},
			counts: pii.Counts{pii.TypePhone: 2},
		},
		"two emails": {
			in:     user("a@example.com, b@example.com, a@example.com"),
			want:   []string{"[EMAIL_1], [EMAIL_2], [EMAIL_1]"},
			counts: pii.Counts{pii.TypeEmail: 3},
		},
		"numbering per type": {
			in:   user("x@example.com 4111111111111111 y@example.com 5500000000000004 +44 20 7946 0958"),
			want: []string{"[EMAIL_1] [CARD_1] [EMAIL_2] [CARD_2] [PHONE_1]"},
			counts: pii.Counts{
				pii.TypeEmail: 2, pii.TypeCard: 2, pii.TypePhone: 1,
			},
		},
		"numbering continues across messages": {
			in: []provider.Message{
				{Role: provider.RoleSystem, Content: "support: help@example.com"},
				{Role: provider.RoleUser, Content: "I am me@example.com, cc help@example.com"},
				{Role: provider.RoleAssistant, Content: "ok"},
				{Role: provider.RoleUser, Content: "and boss@example.com"},
			},
			want:   []string{"support: [EMAIL_1]", "I am [EMAIL_2], cc [EMAIL_1]", "ok", "and [EMAIL_3]"},
			counts: pii.Counts{pii.TypeEmail: 4},
		},
		"all four types": {
			in:   user("e@example.com, +7 912 345-67-89, 4111 1111 1111 1111, GB82WEST12345698765432"),
			want: []string{"[EMAIL_1], [PHONE_1], [CARD_1], [IBAN_1]"},
			counts: pii.Counts{
				pii.TypeEmail: 1, pii.TypePhone: 1, pii.TypeCard: 1, pii.TypeIBAN: 1,
			},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			out, c := pii.Redact(tc.in)
			got := make([]string, len(out))
			for i, m := range out {
				got[i] = m.Content
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("contents = %q,\nwant %q", got, tc.want)
			}
			wantCounts(t, c, tc.counts)
			if d := pii.Detect(tc.in); !maps.Equal(d, c) {
				t.Errorf("Detect = %v, want the counts of Redact %v", d, c)
			}
		})
	}
}

// Name is scanned too and shares the numbering with Content; Role is never touched.
func TestRedactName(t *testing.T) {
	in := []provider.Message{
		{Role: provider.RoleUser, Name: "alice@example.com", Content: "from bob@example.com"},
		{Role: provider.RoleUser, Name: "bob@example.com", Content: "hi alice@example.com"},
		{Role: provider.RoleUser, Name: "carol", Content: "plain"},
	}
	out, c := pii.Redact(in)
	want := []provider.Message{
		{Role: provider.RoleUser, Content: "from [EMAIL_1]", Name: "[EMAIL_2]"},
		{Role: provider.RoleUser, Content: "hi [EMAIL_2]", Name: "[EMAIL_1]"},
		{Role: provider.RoleUser, Content: "plain", Name: "carol"},
	}
	if !slices.Equal(out, want) {
		t.Errorf("Redact = %+v,\nwant %+v", out, want)
	}
	wantCounts(t, c, pii.Counts{pii.TypeEmail: 4})
}

// Redact returns a copy: the caller's messages keep the raw values, so a log of the
// original request is the caller's choice, and a retry can redact again.
func TestRedactDoesNotModifyInput(t *testing.T) {
	in := []provider.Message{
		{Role: provider.RoleUser, Name: "a@example.com", Content: "card 4111 1111 1111 1111"},
		{Role: provider.RoleAssistant, Content: "noted"},
	}
	orig := slices.Clone(in)
	out, c := pii.Redact(in)
	if !slices.Equal(in, orig) {
		t.Errorf("input changed to %+v, want %+v", in, orig)
	}
	if &out[0] == &in[0] {
		t.Error("Redact returned the input slice")
	}
	if strings.Contains(out[0].Content, "4111") || strings.Contains(out[0].Name, "@") {
		t.Errorf("output still holds raw values: %+v", out[0])
	}
	wantCounts(t, c, pii.Counts{pii.TypeEmail: 1, pii.TypeCard: 1})

	// Redacting the same input again gives the same result: no state is shared.
	out2, c2 := pii.Redact(in)
	if !slices.Equal(out, out2) || !maps.Equal(c, c2) {
		t.Errorf("second Redact = %+v %v, want %+v %v", out2, c2, out, c)
	}
}

func TestRedactEmptyInput(t *testing.T) {
	for name, in := range map[string][]provider.Message{
		"nil":      nil,
		"empty":    {},
		"no text":  {{Role: provider.RoleUser}},
		"no match": user("hello there, how are you?"),
	} {
		t.Run(name, func(t *testing.T) {
			out, c := pii.Redact(in)
			if len(out) != len(in) {
				t.Errorf("Redact returned %d messages, want %d", len(out), len(in))
			}
			wantCounts(t, c, pii.Counts{})
			if d := pii.Detect(in); d == nil || len(d) != 0 {
				t.Errorf("Detect = %#v, want an empty non-nil Counts", d)
			}
		})
	}
}

// The placeholders a previous Redact wrote are not detected again.
func TestRedactIdempotent(t *testing.T) {
	in := user("a@example.com +44 20 7946 0958 4111111111111111 GB82WEST12345698765432")
	once, _ := pii.Redact(in)
	twice, c := pii.Redact(once)
	if !slices.Equal(once, twice) {
		t.Errorf("second Redact = %+v, want %+v", twice, once)
	}
	wantCounts(t, c, pii.Counts{})
}

func TestParseMode(t *testing.T) {
	for _, s := range []string{"off", "redact", "block"} {
		m, err := pii.ParseMode(s)
		if err != nil || string(m) != s {
			t.Errorf("ParseMode(%q) = %q, %v", s, m, err)
		}
	}
	for _, s := range []string{"", "OFF", "Redact", " block", "none", "strict", "redacted"} {
		m, err := pii.ParseMode(s)
		if err == nil || m != "" {
			t.Errorf("ParseMode(%q) = %q, %v; want an error", s, m, err)
			continue
		}
		if !strings.Contains(err.Error(), "off, redact or block") {
			t.Errorf("ParseMode(%q) error %q does not list the modes", s, err)
		}
	}
	if pii.ModeOff != "off" || pii.ModeRedact != "redact" || pii.ModeBlock != "block" {
		t.Error("mode constants differ from the pii_mode column values")
	}
}

func TestCounts(t *testing.T) {
	cases := map[string]struct {
		c     pii.Counts
		total int
		types []string
	}{
		"nil":   {c: nil, total: 0, types: []string{}},
		"empty": {c: pii.Counts{}, total: 0, types: []string{}},
		"all": {
			c:     pii.Counts{pii.TypePhone: 2, pii.TypeIBAN: 1, pii.TypeEmail: 3, pii.TypeCard: 4},
			total: 10, types: []string{"card", "email", "iban", "phone"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			if got := tc.c.Total(); got != tc.total {
				t.Errorf("Total = %d, want %d", got, tc.total)
			}
			if got := tc.c.Types(); !slices.Equal(got, tc.types) {
				t.Errorf("Types = %q, want %q", got, tc.types)
			}
		})
	}
}

// A valid card that follows another digit group, joined by a single space or dash, is
// still found: the card pattern takes the whole run of groups and checks every candidate
// in it, not only the ones that start at the first group (LGW-30 regression).
func TestRedactCardAfterDigitGroup(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
	}{
		"year before card": {
			"invoice 2026 4111 1111 1111 1111", "invoice 2026 [CARD_1]", pii.Counts{pii.TypeCard: 1},
		},
		"order number before card": {
			"order 12345 4111 1111 1111 1111", "order 12345 [CARD_1]", pii.Counts{pii.TypeCard: 1},
		},
		// The phone pattern could take "4111" as its last digits (11 + 4 = 15) and cut the
		// card, so a card that runs past the phone takes in the whole phone (approved rule).
		"phone before card": {
			"+7 912 345-67-89 4111 1111 1111 1111", "[CARD_1]", pii.Counts{pii.TypeCard: 1},
		},
		"phone, word, compact card": {
			"+44 20 7946 0958 and 4111111111111111", "[PHONE_1] and [CARD_1]",
			pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
		},
		"two cards in one run": {
			"4111 1111 1111 1111 5500 0000 0000 0004", "[CARD_1] [CARD_2]", pii.Counts{pii.TypeCard: 2},
		},
		"card after a dashed date": {
			"paid 2026-12-05 4111 1111 1111 1111", "paid 2026-12-05 [CARD_1]", pii.Counts{pii.TypeCard: 1},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			for _, leak := range []string{"1111 1111 1111", "0000 0000 0004", "4111111111111111", "4111", "912", "345-67"} {
				if strings.Contains(got, leak) {
					t.Errorf("Redact(%q) = %q: card digits reach the model", tc.in, got)
				}
			}
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
		})
	}
}

// Leaks found in review: a card after "+phone number", a phone right after another
// phone, and a phone after "GMT+3". Every case also checks that no raw digit run of the
// input is left in the output.
func TestRedactPhoneNeighbours(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
		raw      []string // must not appear in the output
	}{
		"phone, year, card": {
			in: "+44 20 7946 0958 2027 4111 1111 1111 1111", want: "[PHONE_1] 2027 [CARD_1]",
			counts: pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
			raw:    []string{"7946", "0958", "4111", "1111 1111"},
		},
		"phone, number, card": {
			in: "+7 912 345-67-89 12345 4111 1111 1111 1111", want: "[PHONE_1] 12345 [CARD_1]",
			counts: pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
			raw:    []string{"912", "345-67", "67-89", "4111", "1111 1111"},
		},
		// The year cannot be told from the phone or the card, so it is redacted with them.
		"phone, year, card merged": {
			in: "+44 20 7946 0958 2026 4111 1111 1111 1111", want: "[PHONE_1] [CARD_1]",
			counts: pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
			raw:    []string{"7946", "0958", "2026", "4111", "1111 1111"},
		},
		"international then national phone": {
			in: "office +44 20 7946 0958 (0161) 496-0000", want: "office [PHONE_1] [PHONE_2]",
			counts: pii.Counts{pii.TypePhone: 2},
			raw:    []string{"7946", "0958", "0161", "496-0000"},
		},
		"two phones in a row": {
			in: "+7 912 345-67-89 (495) 123-45-67", want: "[PHONE_1] [PHONE_2]",
			counts: pii.Counts{pii.TypePhone: 2},
			raw:    []string{"912", "345-67", "495", "123-45-67"},
		},
		// The first phone is valid before the '(' that starts the next one's area code, so
		// it stops there instead of running into the second phone.
		"short phone, then a national phone": {
			in: "+1 2125 550 (495) 123-45-67", want: "[PHONE_1] [PHONE_2]",
			counts: pii.Counts{pii.TypePhone: 2},
			raw:    []string{"2125", "550", "495", "123-45-67", "45-67"},
		},
		// A '(' before any valid prefix belongs to this phone.
		"international phone with an area code in parentheses": {
			in: "+1 (212) 555-0123", want: "[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"212", "555-0123"},
		},
		"international phone with a trunk zero in parentheses": {
			in: "+44 (0) 20 7946 0958", want: "[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"7946", "0958"},
		},
		"phone after a time zone": {
			in: "GMT+3 (495) 123-45-67", want: "GMT+[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1},
			raw:    []string{"495", "123-45-67"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			for _, r := range tc.raw {
				if strings.Contains(got, r) {
					t.Errorf("Redact(%q) = %q: %q reaches the model", tc.in, got, r)
				}
			}
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
			if d := pii.Detect(user(tc.in)); !maps.Equal(d, tc.counts) {
				t.Errorf("Detect = %v, want %v (block mode)", d, tc.counts)
			}
		})
	}
}

// Leaks found by CodeRabbit: a card written right after '+' (too many digits for a
// phone), and a national phone in parentheses glued to a word. Only a '+' right after a
// word is not a phone ("UTC+3").
func TestRedactPlusAndWordBoundaries(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
		raw      []string // must not appear in the output
	}{
		"card right after plus": {
			in: "card +4111111111111111", want: "card +[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111111111"},
		},
		"phone glued to a word": {
			in: "tel(495)123-45-67", want: "tel[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"495", "123-45-67"},
		},
		"glued phone and a time zone": {
			in: "tel(495) 123-45-67 and UTC+3 2026-12-05", want: "tel[PHONE_1] and UTC+3 2026-12-05",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"495", "123-45-67"},
		},
		// 13 digits fit a phone (at most 15), so after '+' they stay one.
		"13 digits after plus stay a phone": {
			in: "+4111111111111", want: "[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"4111"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			for _, r := range tc.raw {
				if strings.Contains(got, r) {
					t.Errorf("Redact(%q) = %q: %q reaches the model", tc.in, got, r)
				}
			}
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
			if d := pii.Detect(user(tc.in)); !maps.Equal(d, tc.counts) {
				t.Errorf("Detect = %v, want %v (block mode)", d, tc.counts)
			}
		})
	}
}

// Leaks found by the second CodeRabbit run: a card after "UTC+3" (not a phone, so the
// card must not wait for 8 phone digits), a card written right after '+' in groups, a
// national phone with a short subscriber part, and a card that shares a group with a
// phone. When a card overlaps a phone, the card placeholder covers whatever part of the
// phone would otherwise be left, so no digit of either is sent.
func TestRedactCardPhoneOverlap(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
		raw      []string // must not appear in the output
	}{
		"card after a time zone": {
			in: "UTC+3 4111111111111111", want: "UTC+3 [CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111111111"},
		},
		"short national phone": {
			in: "(123)4567", want: "[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"123", "4567"},
		},
		"national phone then card": {
			in: "(495) 1234-89 4111 1111 1111 1111", want: "[PHONE_1]-[CARD_1]",
			counts: pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
			raw:    []string{"495", "1234", "4111", "1111 1111"},
		},
		// What is left of the phone after the card took "89" is too short to be a phone,
		// so the card placeholder covers the whole phone.
		"phone taken into the card": {
			in: "(495) 123-89 4111 1111 1111 1111", want: "[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1},
			raw:    []string{"495", "123-89", "123", "4111", "1111 1111"},
		},
		"grouped card right after plus": {
			in: "+4111 1111 1111 1111", want: "+[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111 1111"},
		},
		// A short '+' prefix could be a phone only by taking card digits, so the card takes
		// in the prefix (approved rule: a card that runs past the phone takes the whole phone).
		"card after +1": {
			in: "+1 4111 1111 1111 1111", want: "[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111 1111"},
		},
		"card after +44": {
			in: "+44 4111 1111 1111 1111", want: "[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111 1111", "44"},
		},
		"card after +7 912": {
			in: "+7 912 4111 1111 1111 1111", want: "[CARD_1]",
			counts: pii.Counts{pii.TypeCard: 1}, raw: []string{"4111", "1111 1111", "912"},
		},
		"national phone without a subscriber separator": {
			in: "(01234)567", want: "[PHONE_1]",
			counts: pii.Counts{pii.TypePhone: 1}, raw: []string{"01234", "567"},
		},
		// Five digits are too few for a phone (at least 7).
		"too short for a national phone": {
			in: "(495) 12", want: "(495) 12", counts: pii.Counts{},
		},
		// The phone ends before the card: both keep their own placeholders.
		"full phone, year, card": {
			in: "+44 20 7946 0958 2027 4111 1111 1111 1111", want: "[PHONE_1] 2027 [CARD_1]",
			counts: pii.Counts{pii.TypePhone: 1, pii.TypeCard: 1},
			raw:    []string{"7946", "0958", "4111", "1111 1111"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			for _, r := range tc.raw {
				if strings.Contains(got, r) {
					t.Errorf("Redact(%q) = %q: %q reaches the model", tc.in, got, r)
				}
			}
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
			if d := pii.Detect(user(tc.in)); !maps.Equal(d, tc.counts) {
				t.Errorf("Detect = %v, want %v (block mode)", d, tc.counts)
			}
		})
	}
}

// The first of two adjacent phones is a value of its own: alone in a later message it
// gets the same placeholder, so its key does not include the second phone's digits.
func TestRedactAdjacentPhoneKey(t *testing.T) {
	in := []provider.Message{
		{Role: provider.RoleUser, Content: "+7 912 345-67-89 (495) 123-45-67"},
		{Role: provider.RoleUser, Content: "+7 912 345-67-89"},
		{Role: provider.RoleUser, Content: "(495) 123-45-67"},
	}
	out, c := pii.Redact(in)
	got := []string{out[0].Content, out[1].Content, out[2].Content}
	want := []string{"[PHONE_1] [PHONE_2]", "[PHONE_1]", "[PHONE_2]"}
	if !slices.Equal(got, want) {
		t.Errorf("contents = %q, want %q", got, want)
	}
	wantCounts(t, c, pii.Counts{pii.TypePhone: 4})
}

// The rules for runs of numbers and words: a phone followed by a number stays one phone,
// an IBAN is found inside a run of upper-case words, and when the split is unclear the
// result over-redacts rather than sending part of a value.
func TestRedactRuns(t *testing.T) {
	cases := map[string]struct {
		in, want string
		counts   pii.Counts
	}{
		"phone then year is not a card": {
			"+7 912 345-67-89 2026", "[PHONE_1]", pii.Counts{pii.TypePhone: 1},
		},
		"IBAN between upper-case words": {
			"ref AB12 DE89 3704 0044 0532 0130 00 THANKS", "ref AB12 [IBAN_1] THANKS", pii.Counts{pii.TypeIBAN: 1},
		},
		"two IBANs in one run": {
			"GB82 WEST 1234 5698 7654 32 BE68 5390 0754 7034", "[IBAN_1] [IBAN_2]", pii.Counts{pii.TypeIBAN: 2},
		},
		// Fails mod-97, but its digits pass Luhn: redacted as a card. Accepted.
		"invalid IBAN over-redacted as a card": {
			"DE89 3704 0044 0532 0130 01", "DE89 [CARD_1]", pii.Counts{pii.TypeCard: 1},
		},
		// Lower-case country code: not an IBAN shape (two upper-case letters, two digits).
		"IBAN shape needs upper-case letters": {
			"xx DE89 3704 0044 0532 0130 00", "xx [IBAN_1]", pii.Counts{pii.TypeIBAN: 1},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got, c := redactOne(t, tc.in)
			if got != tc.want {
				t.Errorf("Redact(%q) = %q, want %q", tc.in, got, tc.want)
			}
			wantCounts(t, c, tc.counts)
		})
	}
}

// Long runs of numbers and phone-like text are checked in linear time: candidates are
// bounded by the longest card or IBAN, and phone matches are length-capped. Without -race
// each 1 MB input takes 0.1 to 0.9 s ("+1+1+1..." is the slowest), so 5 s is a wide
// margin; a quadratic scan would take minutes. -race makes the scan about 25 times
// slower, so it runs a quarter of the input with a 20 s bound.
func TestRedactLongInputs(t *testing.T) {
	if testing.Short() {
		t.Skip("large inputs take seconds")
	}
	size, bound := 1<<20, 5*time.Second
	if raceEnabled {
		size, bound = 1<<18, 20*time.Second
	}
	cases := []struct {
		unit string
		// values: every repetition holds a card, so values are found; otherwise none.
		values bool
	}{
		{unit: "1234 "},
		{unit: "+1 1 1 "},
		{unit: "(123) 1 1 "},
		{unit: "1 1 1 "},
		{unit: "A1 "},
		{unit: "(123)1234 4111111111111111 ", values: true},
		{unit: "+1"}, // "+1+1+1...": the slowest input
		{unit: "+1 4111 1111 1111 1111 ", values: true},
	}
	for _, tc := range cases {
		t.Run(tc.unit, func(t *testing.T) {
			in := strings.Repeat(tc.unit, size/len(tc.unit))
			start := time.Now()
			got, c := redactOne(t, in)
			elapsed := time.Since(start)
			t.Logf("%d bytes in %v, counts %v", len(in), elapsed, c)
			if elapsed > bound {
				t.Errorf("Redact took %v, want under %v", elapsed, bound)
			}
			if !tc.values {
				if c.Total() != 0 {
					t.Errorf("counts = %v, want none", c)
				}
				if got != in {
					t.Errorf("Redact changed the input (len %d -> %d)", len(in), len(got))
				}
				return
			}
			if c.Total() == 0 {
				t.Error("counts are empty, want the cards found")
			}
			if strings.Contains(got, "4111") {
				t.Error("card digits are left in the output")
			}
		})
	}
}
