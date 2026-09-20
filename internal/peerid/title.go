package peerid

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// Broadcast is the reserved session target meaning "every live session".
const Broadcast = "*"

// prefixRe is the second reserved form of the `session` field: '#' followed by
// the opening characters of a session id — what the hook renders for an
// untitled sender, so the address a reader sees is one a reader may use.
var prefixRe = regexp.MustCompile(`^#[a-zA-Z0-9-]{8,64}$`)

// IsPrefix reports whether s (normalized) is a session-id prefix address.
func IsPrefix(s string) bool { return prefixRe.MatchString(s) }

// PrefixOf returns the id prefix carried by a '#…' address (without the '#'),
// or "" when s is not one.
func PrefixOf(s string) string {
	if !IsPrefix(s) {
		return ""
	}
	return s[1:]
}

// ValidateTarget checks the value of a `session` field other than Broadcast:
// a title obeying the address grammar, or a '#' id prefix.
func ValidateTarget(s string) error {
	if IsPrefix(s) {
		return nil
	}
	return ValidateTitle(s)
}

// maxTitleRunes bounds a session-title address. Titles become map keys and
// rendered banner content; an unbounded one is abuse.
const maxTitleRunes = 64

// NormalizeTitle canonicalizes a session title used as an address: trims
// surrounding whitespace and applies Unicode NFC. macOS UIs may hand out NFD
// while a keyboard types NFC — two visually identical titles must compare
// equal, or a target silently never matches.
func NormalizeTitle(s string) string {
	return norm.NFC.String(strings.TrimSpace(s))
}

// ValidateTitle checks a normalized title against the address grammar:
// non-empty, ≤ 64 runes, no control characters (a title is rendered inside
// hook banners read by an LLM — a newline is an injection vector, not a
// name), and never the reserved broadcast token.
func ValidateTitle(s string) error {
	if s == "" {
		return fmt.Errorf("empty title")
	}
	if s == Broadcast {
		return fmt.Errorf("%q is reserved for broadcast", Broadcast)
	}
	if IsPrefix(s) {
		return fmt.Errorf("%q is reserved: '#' + the start of a session id addresses that session by id", s)
	}
	if utf8.RuneCountInString(s) > maxTitleRunes {
		return fmt.Errorf("title exceeds %d characters", maxTitleRunes)
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return fmt.Errorf("title contains control characters")
		}
	}
	return nil
}
