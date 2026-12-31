package mcp

import (
	"regexp"
	"strings"
)

const redacted = "[REDACTED]"

type secretPattern struct {
	pattern     *regexp.Regexp
	replacement string
}

var knownSecrets = []secretPattern{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*?PRIVATE KEY(?: BLOCK)?-----.*?(?:-----END [A-Z0-9 ]*?PRIVATE KEY(?: BLOCK)?-----|$)`), redacted},
	{regexp.MustCompile(`\b(?:fg(?:k|r|o|reg|dl)_[A-Za-z0-9_-]{20,}|gh[pousr]_[A-Za-z0-9]{36,255}\b|github_pat_[A-Za-z0-9_]{22,255}|npm_[A-Za-z0-9]{36}\b|xox[abposr]-[A-Za-z0-9-]{10,})`), redacted},
	{regexp.MustCompile(`\b(?:AIza[A-Za-z0-9_-]{35}|[rs]k_(?:live|test)_[A-Za-z0-9]{16,}|(?:AKIA|ASIA|ABIA|ACCA)[A-Z0-9]{16}\b|eyJ[A-Za-z0-9_-]{8,}\.eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,})`), redacted},
	{regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{20,}`), redacted},
	{regexp.MustCompile(`(?i)(\b(?:bearer|basic)\s+)[A-Za-z0-9._~+/-]{16,}=*`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(\b(?:x-api-key|(?:aws_?)?secret_?access_?key)["']?\s*[:=]\s*["']?)[^\s"',;}\[]+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(:_(?:authToken|auth|password)\s*=\s*["']?)[^\s"'\[]+`), `${1}[REDACTED]`},
	{regexp.MustCompile(`(?i)(\b[a-z][a-z0-9+.-]*://)(?:[^\s/?#@'"<>:]*:[^\s/?#@'"<>]+|[^\s/?#@'"<>:]{20,})@`), `${1}[REDACTED]@`},
	{regexp.MustCompile(`(?i)([?&](?:password|passwd|pwd|access_token|api_key|apikey|client_secret|secret|token)=|\b(?:password|passwd)=)[^&\s"'#<>,;\[]+`), `${1}[REDACTED]`},
}

func redact(text, key string, truncated bool) string {
	if truncated {
		// A key can straddle the response cap. Remove any identifiable partial copy.
		for size := min(len(text), len(key)-1); size >= 4; size-- {
			if strings.HasSuffix(text, key[:size]) {
				text = text[:len(text)-size] + redacted
				break
			}
		}
	}
	if key != "" {
		text = strings.ReplaceAll(text, key, redacted)
	}
	for _, secret := range knownSecrets {
		text = secret.pattern.ReplaceAllString(text, secret.replacement)
	}
	return text
}
