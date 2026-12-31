package agentprotocol

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const MaxOutputBytes = 65536

type Output struct {
	ID, Kind, Phase, Content string
	Seq                      int
}

func ParseOutput(kind string, raw any) (Output, bool) {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 2 || kind != "thinking" && kind != "text" {
		return Output{}, false
	}
	id, _ := m["blockId"].(string)
	phase, _ := m["phase"].(string)
	if id == "" || !validReportLength(id) || phase != "delta" && phase != "end" {
		return Output{}, false
	}
	return Output{ID: id, Kind: kind, Phase: phase}, true
}

var (
	privateKey = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----|$)`)
	tokens     = regexp.MustCompile(`\b(?:fg(?:k|r|o|reg|dl)_[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{36,255}\b|github_pat_[A-Za-z0-9_]{22,255}|npm_[A-Za-z0-9]{36}\b|xox[abposr]-[A-Za-z0-9-]{10,}|AIza[0-9A-Za-z_-]{35}|sk-[A-Za-z0-9_-]{20,}|[rs]k_(?:live|test)_[A-Za-z0-9]{16,}|(?:AKIA|ASIA|ABIA|ACCA)[0-9A-Z]{16}\b|eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`)
	labelled   = regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+|(?:\bx-api-key|\b(?:aws_?)?secret_?access_?key|:_(?:authToken|auth|password))["']?\s*[:=]\s*["']?|(?:\b(?:password|passwd)|[?&](?:password|passwd|pwd|access_token|api_key|apikey|client_secret|secret|token))=)[^&\s"'#;,<>]+`)
	userInfo   = regexp.MustCompile(`(://)(?:[^\s/?#@'"<>:]*:[^\s/?#@'"<>]+|[^\s/?#@'"<>:]{20,})@`)
	unfinished = regexp.MustCompile(`(?i)(?:\b(?:fg(?:k|r|o|reg|dl)_|gh[pousr]_|github_pat_|npm_|xox[abposr]-|AIza|sk-|[rs]k_(?:live|test)_|AKIA|ASIA|ABIA|ACCA|eyJ)[A-Za-z0-9_.-]*|(?:\bbearer|\bbasic|\bx-api-key|\b(?:aws_?)?secret_?access_?key|:_(?:authToken|auth|password))["']?\s*(?:[:=]\s*["']?)?\S*|(?:\b(?:password|passwd)|[?&](?:password|passwd|pwd|access_token|api_key|apikey|client_secret|secret|token))=[^&\s"'#<>]*|://[^\s/?#@'"<>]*)$`)
	partial    = func() map[string]bool {
		m := map[string]bool{}
		for _, p := range strings.Fields("fgk_ fgr_ fgo_ fgreg_ fgdl_ ghp_ gho_ ghu_ ghs_ ghr_ github_pat_ npm_ xoxb- xoxa- xoxp- xoxs- xoxr- aiza sk- rk_live_ rk_test_ sk_live_ sk_test_ akia asia abia acca eyj bearer basic x-api-key password= passwd= -----begin :// :_authtoken :_password aws_secret_access_key awssecretaccesskey secret_access_key secretaccesskey ?password= ?passwd= ?pwd= ?access_token= ?api_key= ?apikey= ?client_secret= ?secret= ?token=") {
			for i := 1; i < len(p); i++ {
				m[p[:i]] = true
				if p[0] == '?' {
					m["&"+p[1:i]] = true
				}
			}
		}
		return m
	}()
)

func MaskOutput(text string) string {
	if !strings.ContainsAny(text, "_-:= .\t\n") && !strings.Contains(text, "AIza") && !strings.Contains(text, "AKIA") && !strings.Contains(text, "ASIA") && !strings.Contains(text, "ABIA") && !strings.Contains(text, "ACCA") {
		return text
	}
	if strings.Contains(text, "-----BEGIN") {
		text = privateKey.ReplaceAllString(text, "[REDACTED]")
	}
	text = tokens.ReplaceAllStringFunc(text, func(v string) string {
		if strings.HasPrefix(v, "sk-") && !strings.ContainsAny(v, "0123456789") {
			return v
		}
		return "[REDACTED]"
	})
	text = labelled.ReplaceAllString(text, "$1[REDACTED]")
	return userInfo.ReplaceAllString(text, "$1[REDACTED]@")
}

func LimitOutput(s string) (string, bool) {
	if len(s) <= MaxOutputBytes {
		return s, false
	}
	n := MaxOutputBytes
	for !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}

// A dropped preview is repaired by its complete snapshot, never by a suffix.
type OutputFilter struct {
	tail      string
	left      byte
	published int
	stopped   bool
}

func (f *OutputFilter) Write(piece string, secrets []string, replace *strings.Replacer) string {
	if f.stopped || piece == "" {
		return ""
	}
	if len(piece) > MaxOutputBytes {
		f.stopped = true
		f.tail = ""
		return ""
	}
	text := f.tail + piece
	cut := len(text)
	left := " "
	if f.left != 0 {
		left = string(f.left)
	}
	if m := unfinished.FindStringIndex(left + text); m != nil {
		cut = max(0, m[0]-1)
	}
	if pos := strings.Index(text, "-----BEGIN"); pos >= 0 {
		cut = min(cut, pos)
	}
	start := max(0, len(text)-24)
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	for i := range text[start:] {
		if partial[strings.ToLower(text[start+i:])] {
			cut = min(cut, start+i)
			break
		}
	}
	for _, secret := range secrets {
		if secret == "" {
			continue
		}
		for i := max(0, len(text)-len(secret)+1); i < len(text); i++ {
			if secret[0] == text[i] && strings.HasPrefix(secret, text[i:]) {
				cut = min(cut, i)
				break
			}
		}
	}
	mask := func(raw string) string {
		if replace != nil {
			raw = replace.Replace(raw)
		}
		return MaskOutput(left + raw)[1:]
	}
	safe := mask(text[:cut])
	if cut < len(text) && !strings.HasPrefix(mask(text), safe) {
		safe = ""
		cut = 0
	}
	if len(text)-cut >= 2048 || f.published+len(safe) > MaxOutputBytes {
		f.tail = ""
		f.stopped = true
		return ""
	}
	f.tail = strings.Clone(text[cut:])
	if len(safe) > 0 {
		f.left = safe[len(safe)-1]
		if f.left >= utf8.RuneSelf {
			f.left = ' '
		}
	}
	f.published += len(safe)
	return safe
}
