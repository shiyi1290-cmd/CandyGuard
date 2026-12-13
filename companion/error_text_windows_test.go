package main

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestCleanErrorText(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"  连接超时，稍后再试。  ", "连接超时，稍后再试。"},
		{"[429] Too many requests", "[429] Too many requests"},
		{"[ERROR] failed to connect", "[ERROR] failed to connect"},
		{"Error 429: retry later", "Error 429: retry later"},
		{"Invalid request: missing model", "Invalid request: missing model"},
		{`{"error":"invalid_grant","error_description":"Login expired"}`, "Login expired"},
		{"HTTP 502: upstream\ttimed out\r\ntrace dump", "HTTP 502: upstream timed out"},
		{"\x1b[31m连接\x00超时\u202e。\x1b[0m", "连接超时。"},
		{`{"error":{"message":"账号已停用","code":"account_deactivated","type":"invalid_request_error","param":"private"}}`, "账号已停用 · code=account_deactivated · type=invalid_request_error"},
		{"HTTP 429\r\n" + `{"error":{"message":"Too many requests","type":"rate_limit"}}`, "HTTP 429: Too many requests · type=rate_limit"},
		{"请求失败：\n" + `{"response":{"data":{"error":{"message":"服务暂不可用","code":503}}}}`, "服务暂不可用 · code=503"},
		{`HTTP/1.1 401 Unauthorized: {"error":{"message":"Your token expired","code":"invalid_token"}}`, "HTTP/1.1 401: Your token expired · code=invalid_token"},
		{`{"message":"HTTP 400: {\"error\":{\"message\":\"Bad input\"}}"}`, "HTTP 400: Bad input"},
		{`{"errors":[{"message":"Access denied"},{"message":"unrelated"}],"debug":{"message":"private"}}`, "Access denied"},
		{`{"error":{"code":"quota_exceeded","message":null}}`, "code=quota_exceeded"},
	} {
		if got := cleanErrorText(tc.raw); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestCleanErrorTextPrivateValues(t *testing.T) {
	got := cleanErrorText("Rate limit: a Job.7 OWNER_12", "a", "Job.7", "owner_12", "")
	if got != "Rate limit: *** *** ***" {
		t.Fatal(got)
	}
	for _, raw := range []string{
		`{"error":{"message":"Denied","request":{"message":"private"}},"headers":{"x-test":"private"},"cookie":"private","prompt":"private"}`,
		`HTTP 403: {"message":"Denied","data":"private"} extra diagnostics private`,
		`{"error":{"message":"Denied LEE+private@example.test Bearer private","code":"sk-private"}}`,
		`Denied Authorization: Basic private`,
		`Denied set-Cookie: first=abc; second=private`,
		`Denied headers: {"message":"private"}`,
		`Denied X-Api-Key: private`,
		`Denied refresh_token = "private value"`,
		`Denied token=private`,
		`Denied apiKey: private`,
		`Denied userName=private`,
		`Denied bearer: private`,
		`Denied 令牌：private`,
		`Denied request_id=private`,
		`Denied https://private.test/a?q=private`,
		`Denied ?session=private`,
		`Denied C:\Users\Test Name\private\foo.txt`,
		`Denied \\share\private\file`,
		`Denied /home/private/test`,
		`Denied sk-proj-private`,
		`Denied eyJprivate.abc.def`,
	} {
		got := cleanErrorText(raw)
		if !strings.Contains(got, "Denied") || strings.Contains(got, "private") {
			t.Errorf("%q: got %q", raw, got)
		}
	}
}

func TestCleanErrorTextBounds(t *testing.T) {
	for _, raw := range []string{
		"", " \n\r", "<html>private</html>", `{"message":"partial", "secret":"private"`,
		`{"headers":{"message":"private"},"request":{"error":"private"},"data":"private"}`,
		`{"message":["private"],"type":"Bearer private","code":"sk-private"}`,
		"Bearer private", "Cookie: id=private", "lee@example.test",
		"2026-01-01T12:30:00Z debug private", "DEBUG private",
		"01234567-89ab-cdef-0123-456789abcdef", "13812345678",
		strings.Repeat("a", (64<<10)+1), string([]byte{0xff, 'a'}),
	} {
		if got := cleanErrorText(raw); got != "" {
			t.Errorf("unexpected diagnostic: %q", got)
		}
	}
	got := cleanErrorText(strings.Repeat("服务异常", 100))
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 360 || !strings.HasSuffix(got, "…") {
		t.Errorf("incorrect truncation: %q", got)
	}
}
