package readiness

import (
	"regexp"
	"strings"
)

const maxSanitizedErrLen = 256

var (
	urlUserInfoRe = regexp.MustCompile(`([a-zA-Z][a-zA-Z0-9+.-]*://)([^/\s@]+)@`)
	bearerRe      = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	secretKVRe    = regexp.MustCompile(`(?i)\b(password|passwd|secret|token|api[_-]?key|access[_-]?key|secret[_-]?key|x-amz-credential|x-amz-signature|x-amz-security-token|authorization)(\s*[:=]\s*)([^\s,;'"&]+)`)
)

// SanitizeError produces a compact, non-secret summary of err suitable for
// unauthenticated health/readiness endpoints and logs.
func SanitizeError(err error) string {
	if err == nil {
		return ""
	}
	s := strings.TrimSpace(err.Error())
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "\n", " ")
	s = urlUserInfoRe.ReplaceAllString(s, "${1}[redacted]@")
	s = bearerRe.ReplaceAllString(s, "${1} [redacted]")
	s = secretKVRe.ReplaceAllString(s, "${1}${2}[redacted]")
	if len(s) > maxSanitizedErrLen {
		s = s[:maxSanitizedErrLen] + "..."
	}
	return s
}
