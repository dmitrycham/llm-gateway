// Package pii finds simple personal data in chat messages before they go to a cloud
// provider (ADR-016, spec §2.4: simple patterns only in the first version).
//
// It detects email addresses, phone numbers, card numbers (Luhn check) and IBANs
// (mod-97 check), and replaces each value with a typed placeholder such as [EMAIL_1].
// Names, addresses and free-form identifiers are not detected. The values themselves
// never leave this package: callers get the rewritten text and counts by type.
package pii

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/dmitrycham/llm-gateway/services/gateway/internal/provider"
)

// Mode is an application's policy for personal data sent to cloud routes
// (gateway.applications.pii_mode).
type Mode string

// Modes. Local routes ignore the mode.
const (
	// ModeOff sends messages unchanged.
	ModeOff Mode = "off"
	// ModeRedact replaces every detected value with a placeholder.
	ModeRedact Mode = "redact"
	// ModeBlock refuses a request that contains a detected value.
	ModeBlock Mode = "block"
)

// ParseMode returns the mode named s.
func ParseMode(s string) (Mode, error) {
	switch m := Mode(s); m {
	case ModeOff, ModeRedact, ModeBlock:
		return m, nil
	default:
		return "", fmt.Errorf("pii mode: want off, redact or block, got %q", s)
	}
}

// Types of personal data, used as the keys of Counts and, in upper case, as the
// placeholder prefix.
const (
	TypeEmail = "email"
	TypePhone = "phone"
	TypeCard  = "card"
	TypeIBAN  = "iban"
)

// Counts is the number of values replaced (or found) per type. Only types with a
// non-zero count are present, so an empty map means "checked, nothing found".
type Counts map[string]int

// Total returns the number of values of every type.
func (c Counts) Total() int {
	n := 0
	for _, v := range c {
		n += v
	}
	return n
}

// Types returns the types with a non-zero count, sorted.
func (c Counts) Types() []string {
	return slices.Sorted(maps.Keys(c))
}

// Redact returns a copy of msgs with every detected value in Content and Name replaced
// by a placeholder, and the counts by type. msgs is not modified. Placeholders are
// numbered per type in order of appearance across all messages; the same value gets the
// same placeholder every time, so the model still sees which mentions are the same.
func Redact(msgs []provider.Message) ([]provider.Message, Counts) {
	r := newRedactor()
	out := make([]provider.Message, len(msgs))
	for i, m := range msgs {
		m.Content = r.text(m.Content)
		m.Name = r.text(m.Name)
		out[i] = m
	}
	return out, r.counts
}

// Detect returns the counts Redact would report, without the rewritten messages.
func Detect(msgs []provider.Message) Counts {
	_, c := Redact(msgs)
	return c
}

// search says how a detector takes values out of a pattern match.
type search int

const (
	// searchWhole: the whole match is the value, if it is valid.
	searchWhole search = iota
	// searchPrefix: the longest valid prefix of the match that ends after a digit, outside
	// parentheses. A phone always starts where its pattern starts (at '+' or the area
	// code), but the greedy pattern can run into the next number; the rest of the match
	// is scanned again, so a second phone there is still found.
	searchPrefix
	// searchAnywhere: every valid run of whole groups inside the match, starting and
	// ending at a separator. The pattern takes the whole run of number groups, because a
	// card or IBAN can follow another number ("invoice 2026 4111 1111 1111 1111"), and a
	// match that started at the first number would never check the card.
	searchAnywhere
)

// detector finds one type of value. valid reports whether a candidate is a value of the
// type; norm gives the key that makes two spellings of one value share a placeholder.
type detector struct {
	typ    string
	re     *regexp.Regexp
	valid  func(candidate string) bool
	norm   func(value string) string
	search search
	// minLen and maxLen bound a searchAnywhere candidate by its length without
	// separators, so valid runs only on candidates of a possible length and a long run
	// of numbers costs linear time.
	minLen, maxLen int
	// startOK, if set, rejects a group that cannot start a value, before any candidate
	// that starts with it is built.
	startOK func(group string) bool
	// afterPhone: in a run right after a '+' where the phone detector finds a phone, a
	// value that starts inside the phone counts only if it ends after the phone, and only
	// if the values that start after the phone leave some of those digits unredacted.
	// Otherwise the phone's digits (or the phone and the year after it) could pass as a
	// card, while the phone detector redacts them anyway. A value that runs past the
	// phone is a card the phone would only cut ("+1 4111 1111 1111 1111"); coverPhones
	// then takes in the rest of the phone. A value that starts after the phone is checked
	// as usual, so a card after "+phone 2027" is found. Where the phone detector finds no
	// phone ("UTC+3", or 16 digits in one group), the run is checked as usual.
	afterPhone bool
	// coverPhones: a value that overlaps a phone the phone detector would find takes in
	// the part of the phone that would be left too short to be found on its own, so no
	// phone digits are sent ("(495) 123-89 4111 1111 1111 1111"). It runs before the
	// phone detector, so a card does not lose its first groups to a phone match.
	coverPhones bool
	// noPlusAfterWord rejects a match that starts with '+' right after a letter or digit,
	// such as the "+3" of "UTC+3". A match that starts with '(' after a word ("tel(495)
	// 123-45-67") is still a phone.
	noPlusAfterWord bool
}

// The order matters: a later detector never sees text an earlier one replaced. Email
// goes first because its local part may hold digits; IBAN before card because an IBAN
// holds a long digit run; card before phone because a phone pattern would otherwise take
// the first groups of a card that follows it.
var detectors = []detector{
	{
		typ:   TypeEmail,
		re:    regexp.MustCompile(`[A-Za-z0-9._%+-]+@[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*\.[A-Za-z]{2,}`),
		valid: func(string) bool { return true },
		norm:  strings.ToLower,
	},
	{
		// A run of upper-case words and numbers separated by single spaces; validIBAN
		// checks the shape (country, check digits) and mod-97 of each candidate.
		typ:     TypeIBAN,
		re:      regexp.MustCompile(`\b[A-Z0-9]+(?: [A-Z0-9]+)*\b`),
		valid:   validIBAN,
		norm:    func(v string) string { return strings.ReplaceAll(v, " ", "") },
		search:  searchAnywhere,
		minLen:  15,
		maxLen:  34,
		startOK: ibanStart,
	},
	{
		// A run of digit groups separated by single spaces or dashes; validCard wants 13
		// to 19 digits that pass the Luhn check.
		typ:         TypeCard,
		re:          regexp.MustCompile(`\b[0-9]+(?:[ -][0-9]+)*\b`),
		valid:       validCard,
		norm:        digits,
		search:      searchAnywhere,
		minLen:      13,
		maxLen:      19,
		afterPhone:  true,
		coverPhones: true,
	},
	{
		// International (leading '+') or national with a 3 to 5 digit area code in
		// parentheses. A bare digit run is never a phone, so order numbers and dates do not
		// match. The length caps keep every match short: a phone has at most 15 digits.
		typ: TypePhone,
		re: regexp.MustCompile(
			`\+[0-9][0-9 ().-]{6,40}[0-9]|(?:\b[0-9]{1,2}[ -]?)?\([0-9]{3,5}\)[ -]?[0-9][0-9 -]{0,30}[0-9]`),
		valid:           validPhone,
		norm:            digits,
		search:          searchPrefix,
		noPlusAfterWord: true,
	},
}

type redactor struct {
	counts Counts
	// seen maps type + normalized value to its placeholder.
	seen map[string]string
	next map[string]int
}

func newRedactor() *redactor {
	return &redactor{counts: Counts{}, seen: map[string]string{}, next: map[string]int{}}
}

// phoneDetector is the detector coverPhones asks where the phones are.
var phoneDetector = func() detector {
	for _, d := range detectors {
		if d.typ == TypePhone {
			return d
		}
	}
	panic("pii: no phone detector")
}()

// text runs every detector over s in order and returns the rewritten text.
func (r *redactor) text(s string) string {
	if s == "" {
		return s
	}
	for _, d := range detectors {
		vs := d.find(s)
		if d.coverPhones && len(vs) > 0 {
			vs = coverPhones(s, vs, phoneDetector.find(s))
		}
		s = r.replace(d, s, vs)
	}
	return s
}

// replace puts a placeholder in place of each span of s.
func (r *redactor) replace(d detector, s string, vs []span) string {
	if len(vs) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	for _, v := range vs {
		b.WriteString(s[last:v.start])
		b.WriteString(r.placeholder(d, s[v.start:v.end]))
		last = v.end
	}
	b.WriteString(s[last:])
	return b.String()
}

// find returns the spans of the values d finds in s, in order and not overlapping. It
// scans from a moving offset rather than taking all matches at once: when a phone match
// yields no value, or only a prefix, the rest of the match may hold another phone
// ("GMT+3 (495) 123-45-67", or two phones in a row), so the scan resumes inside it.
func (d detector) find(s string) []span {
	var out []span
	for pos := 0; pos < len(s); {
		m := d.re.FindStringIndex(s[pos:])
		if m == nil {
			break
		}
		start, end := pos+m[0], pos+m[1]
		vs := d.values(s, start, end)
		out = append(out, vs...)
		switch {
		case d.search != searchPrefix:
			// The whole match was examined.
			pos = end
		case len(vs) > 0:
			pos = vs[len(vs)-1].end
		default:
			pos = start + 1
		}
	}
	return out
}

// coverPhones widens each value in vs over the parts of an overlapping phone in phones
// that the phone detector would not find on their own once the value is replaced. Both
// lists are sorted; the result is sorted and merged.
func coverPhones(s string, vs, phones []span) []span {
	out := make([]span, 0, len(vs))
	j := 0
	for _, v := range vs {
		for j < len(phones) && phones[j].end <= v.start {
			j++
		}
		for k := j; k < len(phones) && phones[k].start < v.end; k++ {
			p := phones[k]
			if p.start < v.start && !phoneCovers(s[p.start:v.start]) {
				v.start = p.start
			}
			if p.end > v.end && !phoneCovers(s[v.end:p.end]) {
				v.end = p.end
			}
		}
		if n := len(out); n > 0 && v.start < out[n-1].end {
			out[n-1].end = max(out[n-1].end, v.end)
		} else {
			out = append(out, v)
		}
	}
	return out
}

// phoneCovers reports whether the phone detector, run on part alone, replaces every
// digit of it.
func phoneCovers(part string) bool {
	return digitsCovered(part, 0, len(part), phoneDetector.find(part))
}

type span struct{ start, end int }

// maxPhoneDigits is the most digits a phone number has (E.164).
const maxPhoneDigits = 15

// values returns the spans of s[start:end] to replace, in order and not overlapping.
func (d detector) values(s string, start, end int) []span {
	if d.noPlusAfterWord && s[start] == '+' && start > 0 && isWordByte(s[start-1]) {
		return nil
	}
	switch d.search {
	case searchPrefix:
		if n := longestValidPrefix(s[start:end], d.valid); n > 0 {
			return []span{{start, start + n}}
		}
		return nil
	case searchAnywhere:
		return d.anywhere(s, start, end)
	case searchWhole:
		if d.valid(s[start:end]) {
			return []span{{start, end}}
		}
	}
	return nil
}

// anywhere checks every candidate in s[start:end] that starts at a group and ends at a
// group, with minLen to maxLen characters besides separators. Overlapping valid
// candidates are merged into one span: when the split between two numbers is unclear,
// both are replaced, so the error is redacting too much, never sending part of a value.
// Each group starts at most maxLen candidates, so the cost is linear in the run.
func (d detector) anywhere(s string, start, end int) []span {
	groups := groupsOf(s, start, end)
	phoneEnd := -1 // end of the phone the run starts with, if any
	if d.afterPhone {
		phoneEnd = leadingPhoneEnd(s, start)
	}
	var out []span
	cross := span{-1, -1} // the widest value that starts inside the phone and ends after it
	for i, g := range groups {
		if d.startOK != nil && !d.startOK(s[g.start:g.end]) {
			continue
		}
		inPhone := g.start < phoneEnd
		n := 0
		for _, h := range groups[i:] {
			if n += h.end - h.start; n > d.maxLen {
				break
			}
			if inPhone && h.end <= phoneEnd {
				continue
			}
			if n < d.minLen || !d.valid(s[g.start:h.end]) {
				continue
			}
			if inPhone {
				if cross.start < 0 {
					cross.start = g.start
				}
				cross.end = max(cross.end, h.end)
				continue
			}
			out = addSpan(out, span{g.start, h.end})
		}
	}
	// A value across the phone's end is used only when the values after the phone leave
	// some of its digits after the phone unredacted: otherwise the phone and the card
	// after it ("+7 912 345-67-89 4111 1111 1111 1111") stay two values, not one.
	if cross.start >= 0 && !digitsCovered(s, phoneEnd, cross.end, out) {
		// cross starts before every span in out, which all start after the phone.
		merged := []span{cross}
		for _, v := range out {
			merged = addSpan(merged, v)
		}
		out = merged
	}
	return out
}

// addSpan appends v to out, sorted by start, merging it into the last span when they
// overlap.
func addSpan(out []span, v span) []span {
	if n := len(out); n > 0 && v.start < out[n-1].end {
		out[n-1].end = max(out[n-1].end, v.end)
		return out
	}
	return append(out, v)
}

// digitsCovered reports whether every digit of s[from:to] lies in one of the sorted
// spans vs.
func digitsCovered(s string, from, to int, vs []span) bool {
	k := 0
	for i := from; i < to; i++ {
		if !isDigit(s[i]) {
			continue
		}
		for k < len(vs) && vs[k].end <= i {
			k++
		}
		if k == len(vs) || i < vs[k].start {
			return false
		}
	}
	return true
}

// maxPhoneMatch is the longest text the international phone pattern matches: '+', a
// digit, at most 40 more characters and a final digit.
const maxPhoneMatch = 43

// leadingPhoneEnd returns the end of the phone the phone detector finds at the '+'
// right before start, or -1 if there is none. It searches only a window as long as the
// longest phone match, so a text of many short runs after '+' costs linear time.
func leadingPhoneEnd(s string, start int) int {
	if start == 0 || s[start-1] != '+' {
		return -1
	}
	m := phoneDetector.re.FindStringIndex(s[start-1 : min(len(s), start-1+maxPhoneMatch)])
	if m == nil || m[0] != 0 {
		return -1
	}
	vs := phoneDetector.values(s, start-1, start-1+m[1])
	if len(vs) == 0 {
		return -1
	}
	return vs[0].end
}

// groupsOf splits s[start:end] at separators into its groups of letters and digits.
func groupsOf(s string, start, end int) []span {
	var out []span
	for i := start; i < end; {
		for i < end && isSeparator(s[i]) {
			i++
		}
		j := i
		for j < end && !isSeparator(s[j]) {
			j++
		}
		if j > i {
			out = append(out, span{i, j})
		}
		i = j
	}
	return out
}

func isWordByte(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c == '_'
}

// placeholder returns the placeholder of value and counts the occurrence.
func (r *redactor) placeholder(d detector, value string) string {
	r.counts[d.typ]++
	key := d.typ + "\x00" + d.norm(value)
	if p, ok := r.seen[key]; ok {
		return p
	}
	r.next[d.typ]++
	p := "[" + strings.ToUpper(d.typ) + "_" + strconv.Itoa(r.next[d.typ]) + "]"
	r.seen[key] = p
	return p
}

// longestValidPrefix returns the length of the longest prefix of match that ends with a
// digit followed by a separator (or the end), has no open parenthesis, and passes valid;
// or 0. A greedy phone pattern can run into the next number ("+7 912 345-67-89 2026") or
// the next phone's area code, which must not be cut in half. It stops after 15 digits,
// the most a phone has, and at a '(' once a valid prefix exists: that '(' starts the next
// phone's area code ("+1 2125 550 (495) 123-45-67"), while a '(' before the phone is
// complete belongs to it ("+1 (212) 555-0123").
func longestValidPrefix(match string, valid func(string) bool) int {
	best, n, depth := 0, 0, 0
	for i := range len(match) {
		switch c := match[i]; {
		case c == '(':
			if best > 0 {
				return best
			}
			depth++
		case c == ')':
			depth--
		case isDigit(c):
			if n++; n > maxPhoneDigits {
				return best
			}
			if depth == 0 && (i+1 == len(match) || isSeparator(match[i+1])) && valid(match[:i+1]) {
				best = i + 1
			}
		}
	}
	return best
}

func isSeparator(c byte) bool {
	return c == ' ' || c == '-' || c == '.' || c == '(' || c == ')'
}

func digits(s string) string {
	var b strings.Builder
	for i := range len(s) {
		if s[i] >= '0' && s[i] <= '9' {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// validCard applies the Luhn check to a 13 to 19 digit number. Separators are skipped
// in place: it runs on many candidates, so it does not allocate.
func validCard(s string) bool {
	sum, i := 0, 0
	for j := len(s) - 1; j >= 0; j-- {
		if !isDigit(s[j]) {
			continue
		}
		n := int(s[j] - '0')
		if i%2 == 1 {
			n *= 2
			if n > 9 {
				n -= 9
			}
		}
		sum += n
		i++
	}
	return i >= 13 && i <= 19 && sum%10 == 0
}

// ibanStart reports whether a group can start an IBAN: it begins with the country code
// and the check digits. IBANs are printed compact or in groups of four, so the first
// group holds all four.
func ibanStart(g string) bool {
	return len(g) >= 4 && isUpper(g[0]) && isUpper(g[1]) && isDigit(g[2]) && isDigit(g[3])
}

func isUpper(c byte) bool { return c >= 'A' && c <= 'Z' }

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

// validIBAN checks the shape (two letters, two check digits) and applies the ISO 13616
// mod-97 check: move the first four characters to the end, turn letters into 10..35,
// and the number mod 97 must be 1.
func validIBAN(s string) bool {
	v := strings.ReplaceAll(s, " ", "")
	if len(v) < 15 || len(v) > 34 || !isUpper(v[0]) || !isUpper(v[1]) || !isDigit(v[2]) || !isDigit(v[3]) {
		return false
	}
	rem := 0
	for _, c := range v[4:] + v[:4] {
		switch {
		case c >= '0' && c <= '9':
			rem = (rem*10 + int(c-'0')) % 97
		case c >= 'A' && c <= 'Z':
			rem = (rem*100 + int(c-'A') + 10) % 97
		default:
			return false
		}
	}
	return rem == 1
}

// validPhone accepts 8 to 15 digits (E.164 allows at most 15) for an international
// number, and 7 to 15 for a national one with a parenthesized area code.
func validPhone(s string) bool {
	n := len(digits(s))
	if strings.HasPrefix(s, "+") {
		return n >= 8 && n <= maxPhoneDigits
	}
	return n >= 7 && n <= maxPhoneDigits
}
