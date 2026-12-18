package report

import "regexp"

var secretPatterns = []*regexp.Regexp{
	regexp.MustCompile(`sk-(?:ant-|proj-|live-|test-)?[A-Za-z0-9_-]{12,}`),
	regexp.MustCompile(`ghp_[A-Za-z0-9]{20,}`),
	regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`),
	regexp.MustCompile(`AKIA[0-9A-Z]{16}`),
	regexp.MustCompile(`Bearer\s+[A-Za-z0-9._-]{16,}`),
	regexp.MustCompile(`(?i)(?:API_KEY|SECRET_KEY|ACCESS_TOKEN|MAGPIE_API_KEY)\s*[:=]\s*(?:"(?:\\.|[^"\\\r\n])+"|'(?:\\.|[^'\\\r\n])+'|[^\s"']+)`),
}

var hostPathPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)[A-Z]:\\Users\\[^\\/\s"']+`),
	regexp.MustCompile(`/(?:Users|home)/[^/\s"']+`),
}

// RedactText strips known secret patterns and host user home paths before external bundle export.
func RedactText(s string) string {
	out := s
	for _, re := range secretPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_SECRET]")
	}
	for _, re := range hostPathPatterns {
		out = re.ReplaceAllString(out, "[REDACTED_PATH]")
	}
	return out
}
