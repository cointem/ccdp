package projectmemory

import (
	"regexp"
	"strings"
)

var secretPatterns = []*regexp.Regexp{
	// PEM private key blocks.
	regexp.MustCompile(`(?i)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`),
	// Well-known provider/platform API tokens.
	regexp.MustCompile(`\b(?:sk-(?:proj-|ant-|live-|test-)?[A-Za-z0-9_-]{20,}|rk_live_[A-Za-z0-9]{16,})\b`),
	regexp.MustCompile(`\b(?:ghp|gho|ghu|ghs|ghr)_[A-Za-z0-9]{20,}\b`),
	regexp.MustCompile(`\bgithub_pat_[A-Za-z0-9_]{20,}\b`),
	regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`),
	regexp.MustCompile(`\bxox[baprs]-[0-9A-Za-z-]{16,}\b`),
	regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`),
	// JWT tokens (three base64url segments starting with eyJ).
	regexp.MustCompile(`\beyJ[A-Za-z0-9_-]{10,}\.eyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
	// Authorization headers with concrete tokens.
	regexp.MustCompile(`(?i)\b(?:bearer|basic)\s+[A-Za-z0-9._~+/=-]{20,}\b`),
	// Credentials embedded in URLs (scheme://user:pass@host).
	regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/:@]+:[^\s/@]{6,}@[^\s/]+`),
	// Explicit credential assignments (e.g. api_key="...", password=...).
	regexp.MustCompile(`(?i)\b(?:api[_-]?key|access[_-]?token|auth[_-]?token|secret[_-]?key|client[_-]?secret|private[_-]?key|password|passwd)\b\s*[:=]\s*["']?([A-Za-z0-9_./+=-]{16,})["']?`),
}

func containsSecret(text string) bool {
	if text == "" {
		return false
	}
	genericIndex := len(secretPatterns) - 1
	for i, re := range secretPatterns {
		matches := re.FindAllStringSubmatch(text, -1)
		for _, m := range matches {
			if i < genericIndex {
				return true
			}
			candidate := m[0]
			if len(m) > 1 {
				candidate = m[1]
			}
			if !looksLikePlaceholder(candidate) {
				return true
			}
		}
	}
	return false
}

func looksLikePlaceholder(value string) bool {
	lower := strings.ToLower(strings.TrimSpace(value))
	for _, marker := range []string{"example", "placeholder", "your_", "your-", "dummy", "changeme", "replace", "redacted", "xxxxxx", "000000", "123456"} {
		if strings.Contains(lower, marker) {
			return true
		}
	}
	return strings.HasPrefix(lower, "$") || strings.HasPrefix(lower, "<")
}
