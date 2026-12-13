package main

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const privateErrorField = `^request\s*[:=：]|\b(?:headers?|(?:proxy-)?authorization|auth|bearer|(?:set-)?cookies?|x-[\w-]+|` +
	`content-[\w-]+|user-agent|host|query|payload|prompt|stack|trace|path|user(?:name)?|account|email|pwd|` +
	`[\w-]*(?:token|secret|password|passwd|session|key|credential|_id)|` +
	`(?:account|user|task|run|request|org|project|session)[ -]?id|id|api key(?: provided)?)["']?\s*[:=：]|` +
	`(?:令牌|密钥|密码|邮箱|账号|用户ID|任务ID)\s*[:=：]`

var (
	errorHTTP = regexp.MustCompile(`(?i)\bHTTP(?:/\d(?:\.\d)?)?[ \t:=：]*[45]\d\d\b`)
	errorCode = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,64}$`)
	errorANSI = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	errorTag  = regexp.MustCompile(`(?i)^\[(?:error|err|warn(?:ing)?|(?:http )?[45]\d\d)\]`)
	errorMeta = regexp.MustCompile(`(?i)` + privateErrorField)

	// Stop at metadata rather than guessing where an unquoted value, a
	// multi-cookie header or a path containing spaces ends.
	errorTail = regexp.MustCompile(`(?i)^(?:\d{4}-\d\d-\d\d[T ]\d\d:|(?:DEBUG|TRACE|INFO)\b)|` +
		`[\r\n\x{2028}\x{2029}<>]|-----BEGIN|[?&]\S|\bbody\s*[:=：]|` +
		`\b[a-z]:[\\/]|\\|(?:^|[\s'":(：])(?:~|\.\.?)?/|` + privateErrorField)
	errorSecret = regexp.MustCompile(`(?i)(?:https?|wss?|file)://\S+|\b(?:bearer|basic)\s+\S+|[\w.+%'-]+(?:@|%40)[\w.-]+|` +
		`\b(?:(?:sk|sess|acct)[_-]|(?:org|proj|user|account)-|eyJ)\S+|\b[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}\b|` +
		`(?:\d{1,3}\.){3}\d{1,3}|\d{9,}|[a-z0-9]{24,}`)
)

// cleanErrorText is a display projection only, never a result classifier.
func cleanErrorText(raw string, private ...string) string {
	if len(raw) > 64<<10 || !utf8.ValidString(raw) {
		return ""
	}
	s := errorSummary(raw, 0)
	for _, id := range private {
		id = strings.TrimSpace(id)
		if id == "" || !strings.Contains(strings.ToLower(s), strings.ToLower(id)) {
			continue
		}
		if len(id) > 512 || !utf8.ValidString(id) {
			return ""
		}
		pattern := regexp.QuoteMeta(id)
		if len(id) < 4 && errorCode.MatchString(id) {
			pattern = `\b` + pattern + `\b`
		}
		s = regexp.MustCompile("(?i)"+pattern).ReplaceAllString(s, "***")
	}
	if !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }) {
		return ""
	}
	if r := []rune(s); len(r) > 360 {
		return string(r[:359]) + "…"
	}
	return s
}

// Only descend through error envelopes. Other subtrees (including headers
// and request data) may contain their own unrelated "message" fields.
func errorSummary(v any, depth int) string {
	if depth > 8 {
		return ""
	}
	switch x := v.(type) {
	case map[string]any:
		var parts []string
		fields := []string{"error", "errors", "message", "detail", "error_description", "cause", "response", "data"}
		if _, plain := x["error"].(string); plain {
			fields = []string{"message", "error_description", "detail", "error"}
		}
		for _, key := range fields {
			if _, plain := x[key].(string); plain && (key == "response" || key == "data") {
				continue
			}
			if msg := errorSummary(x[key], depth+1); msg != "" {
				parts = append(parts, msg)
				break
			}
		}
		for _, key := range []string{"code", "type"} {
			value, _ := x[key].(string)
			if n, ok := x[key].(json.Number); ok {
				value = n.String()
			}
			if errorCode.MatchString(value) && !errorSecret.MatchString(value) {
				parts = append(parts, key+"="+value)
			}
		}
		return strings.Join(parts, " · ")
	case []any:
		if len(x) > 0 {
			if obj, ok := x[0].(map[string]any); ok {
				return errorSummary(obj, depth+1)
			}
		}
	case string:
		s := strings.TrimSpace(errorANSI.ReplaceAllString(x, ""))
		tag := errorTag.FindString(s)
		if i := strings.IndexAny(s[len(tag):], "{["); i >= 0 {
			i += len(tag)
			prefix := s[:i]
			if errorMeta.MatchString(prefix[strings.LastIndexAny(prefix, "\r\n")+1:]) {
				return errorSummary(prefix, depth+1)
			}
			status := strings.Join(strings.Fields(errorHTTP.FindString(prefix)), " ")
			var obj any
			decoder := json.NewDecoder(strings.NewReader(s[i:]))
			decoder.UseNumber()
			if decoder.Decode(&obj) != nil {
				return status // Never fall back to raw malformed JSON.
			}
			msg := errorSummary(obj, depth+1)
			if status != "" && msg != "" {
				return status + ": " + msg
			}
			return status + msg
		}
		s = strings.Map(func(r rune) rune {
			switch {
			case r == '\t':
				return ' '
			case r == '\r' || r == '\n':
				return r
			case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
				return -1
			}
			return r
		}, s)
		if pos := errorTail.FindStringIndex(s); pos != nil {
			s = s[:pos[0]]
		}
		return strings.Join(strings.Fields(errorSecret.ReplaceAllString(s, "***")), " ")
	}
	return ""
}
