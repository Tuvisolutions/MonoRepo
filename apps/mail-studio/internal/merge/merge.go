// Package merge renders {{placeholder}} templates against client values.
//
// Syntax: {{ key }} or {{ key | inline fallback }}. Keys are case-insensitive
// and normalised to lower snake case. Resolution order for a value is: the
// client's value, the inline fallback, the placeholder's default fallback,
// then an empty string (reported as missing).
package merge

import (
	"html"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

var tokenPattern = regexp.MustCompile(`\{\{\s*([A-Za-z][A-Za-z0-9_]*)\s*(?:\|([^{}]*))?\}\}`)

var keyPattern = regexp.MustCompile(`^[a-z][a-z0-9_]{0,47}$`)

// EmailKey is the built-in placeholder that always holds the recipient address.
const EmailKey = "email"

type Placeholder struct {
	Key      string
	Label    string
	Fallback string
}

// ValidKey reports whether key is an acceptable placeholder key.
func ValidKey(key string) bool { return keyPattern.MatchString(key) }

// Slug converts a free-form spreadsheet header into a placeholder key, e.g.
// "First Name" -> "first_name", "E-mail Address" -> "e_mail_address".
func Slug(header string) string {
	var b strings.Builder
	lastUnderscore := true
	for _, r := range strings.ToLower(strings.TrimSpace(header)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			lastUnderscore = false
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			// Non-ASCII letters are dropped to keep keys typeable.
		default:
			if !lastUnderscore {
				b.WriteByte('_')
				lastUnderscore = true
			}
		}
	}
	slug := strings.Trim(b.String(), "_")
	if slug == "" {
		return ""
	}
	if slug[0] >= '0' && slug[0] <= '9' {
		slug = "f_" + slug
	}
	if len(slug) > 48 {
		slug = strings.TrimRight(slug[:48], "_")
	}
	return slug
}

// Keys returns the distinct lower-case keys referenced by a template, in
// order of first appearance.
func Keys(templates ...string) []string {
	seen := map[string]bool{}
	var keys []string
	for _, tpl := range templates {
		for _, match := range tokenPattern.FindAllStringSubmatch(tpl, -1) {
			key := strings.ToLower(match[1])
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
	}
	return keys
}

// Unknown returns referenced keys that are not defined placeholders.
func Unknown(defs map[string]Placeholder, templates ...string) []string {
	var unknown []string
	for _, key := range Keys(templates...) {
		if _, ok := defs[key]; !ok && key != EmailKey {
			unknown = append(unknown, key)
		}
	}
	return unknown
}

type Options struct {
	EscapeHTML bool // escape substituted values (HTML bodies)
	SingleLine bool // collapse CR/LF in values (subjects)
}

// Render substitutes placeholders. It returns the rendered text and the
// sorted list of keys that resolved to an empty value.
func Render(tpl string, values map[string]string, defs map[string]Placeholder, opts Options) (string, []string) {
	missing := map[string]bool{}
	out := tokenPattern.ReplaceAllStringFunc(tpl, func(token string) string {
		match := tokenPattern.FindStringSubmatch(token)
		key := strings.ToLower(match[1])
		value := strings.TrimSpace(values[key])
		if value == "" && len(match) > 2 {
			value = strings.TrimSpace(match[2])
		}
		if value == "" {
			if def, ok := defs[key]; ok {
				value = strings.TrimSpace(def.Fallback)
			}
		}
		if value == "" {
			missing[key] = true
		}
		if opts.SingleLine {
			value = strings.Join(strings.Fields(value), " ")
		}
		if opts.EscapeHTML {
			value = html.EscapeString(value)
		}
		return value
	})
	if opts.SingleLine {
		out = strings.Join(strings.FieldsFunc(out, func(r rune) bool { return r == '\r' || r == '\n' }), " ")
	}
	keys := make([]string, 0, len(missing))
	for key := range missing {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return out, keys
}

var tagPattern = regexp.MustCompile(`(?s)<(script|style)[^>]*>.*?</(script|style)>|<[^>]+>`)
var blockTagPattern = regexp.MustCompile(`(?i)<\s*(br|/p|/div|/li|/tr|/h[1-6])\s*/?>`)

// HTMLToText produces a readable plain-text alternative for an HTML body.
func HTMLToText(body string) string {
	text := blockTagPattern.ReplaceAllString(body, "\n")
	text = tagPattern.ReplaceAllString(text, "")
	text = html.UnescapeString(text)
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []string
	blank := 0
	for _, line := range lines {
		line = strings.TrimRight(strings.Join(strings.Fields(line), " "), " ")
		if line == "" {
			blank++
			if blank > 1 {
				continue
			}
		} else {
			blank = 0
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// TextToHTML converts a plain-text body into minimal escaped HTML for previews.
func TextToHTML(body string) string {
	return strings.ReplaceAll(html.EscapeString(body), "\n", "<br>\n")
}
