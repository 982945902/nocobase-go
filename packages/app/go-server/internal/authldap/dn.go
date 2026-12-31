package authldap

import (
	"encoding/hex"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/go-ldap/ldap/v3"
)

var dnTypePattern = regexp.MustCompile(`^(?:[A-Za-z][A-Za-z0-9-]*|[0-9]+(?:\.[0-9]+)*)$`)
var namingOIDs = map[string]string{
	"2.5.4.3": "cn", "2.5.4.11": "ou", "2.5.4.10": "o", "0.9.2342.19200300.100.1.25": "dc",
	"2.5.4.7": "l", "2.5.4.8": "st", "2.5.4.6": "c", "0.9.2342.19200300.100.1.1": "uid",
}

// groupDN keeps BER values distinct from strings and folds only naming
// attributes with a known case-insensitive matching rule.
func groupDN(value string) (key, leading string, valid bool) {
	if !utf8.ValidString(value) {
		return "", "", false
	}
	var result strings.Builder
	var attributes []string
	for {
		part, rest, next := nextDNAttribute(value)
		typeText, text, found := strings.Cut(part, "=")
		kind := strings.ToLower(strings.TrimSpace(typeText))
		if !found || !dnTypePattern.MatchString(kind) {
			return "", "", false
		}
		if known := namingOIDs[kind]; known != "" {
			kind = known
		}
		text = strings.TrimLeft(text, " ")
		if strings.HasPrefix(text, "#") {
			raw := strings.TrimRight(text[1:], " ")
			if _, err := hex.DecodeString(raw); raw == "" || err != nil {
				return "", "", false
			}
			attributes = append(attributes, kind+"#"+strings.ToLower(raw))
		} else {
			parsed, err := ldap.ParseDN(part)
			if err != nil || len(parsed.RDNs) != 1 || len(parsed.RDNs[0].Attributes) != 1 {
				return "", "", false
			}
			decoded := parsed.RDNs[0].Attributes[0].Value
			if !utf8.ValidString(decoded) {
				return "", "", false
			}
			if result.Len() == 0 && len(attributes) == 0 && next != '+' {
				leading = decoded
			}
			switch kind {
			case "cn", "ou", "o", "dc", "l", "st", "c", "uid":
				decoded = strings.ToLower(decoded)
			}
			attributes = append(attributes, kind+"="+strconv.Quote(decoded))
		}
		if next != '+' {
			slices.Sort(attributes)
			if result.Len() > 0 {
				result.WriteByte(',')
			}
			result.WriteString(strings.Join(attributes, "+"))
			attributes = attributes[:0]
		}
		if next == 0 {
			return result.String(), leading, true
		}
		value = rest
	}
}

func nextDNAttribute(text string) (part, rest string, separator byte) {
	escaped := false
	for i := range len(text) {
		char := text[i]
		if escaped {
			escaped = false
			continue
		}
		switch char {
		case '\\':
			escaped = true
		case ',', ';', '+':
			return text[:i], text[i+1:], char
		}
	}
	return text, "", 0
}

func renderUserDN(template, username string) string {
	return render(template, strings.ReplaceAll(ldap.EscapeDN(username), "=", `\=`), "")
}
