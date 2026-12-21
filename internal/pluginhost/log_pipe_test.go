package pluginhost

import (
	"strings"
	"sync"
	"testing"
)

type capturedPluginLog struct {
	scope  string
	level  string
	msg    string
	fields map[string]any
}

type memoryPluginLogSink struct {
	mu   sync.Mutex
	logs []capturedPluginLog
}

func (s *memoryPluginLogSink) WritePluginLog(scope, level, msg string, fields map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logs = append(s.logs, capturedPluginLog{
		scope:  scope,
		level:  level,
		msg:    msg,
		fields: fields,
	})
}

func TestSanitizeLogText_WordBoundariesAndSecrets(t *testing.T) {
	// 普通字段词尾（ok= / task= / streak= / autosign=）绝不应被误脱敏
	benign := `站点任务完成 ok=true task=signin streak=12 autosign=true mode=all`
	if got := SanitizeLogText(benign); got != benign {
		t.Fatalf("普通日志文本被误脱敏:\nwant: %s\ngot:  %s", benign, got)
	}

	// 敏感 KV / Bearer / URL Query 参数必须彻底脱敏
	secretCases := []struct {
		name   string
		in     string
		secret string
	}{
		{name: "bearer", in: "Authorization: Bearer eyJhbGciOiJIUzI1NiJ9", secret: "eyJhbGciOiJIUzI1NiJ9"},
		{name: "cookie", in: "req cookie=c_secure_uid=12345;c_secure_pass=deadbeef", secret: "deadbeef"},
		{name: "api_key", in: "headers api_key=sk_live_987654321", secret: "sk_live_987654321"},
		{name: "url_sign_k", in: "GET https://cdn.example.com/file?sign=abc123def&k=mykey999&t=170000", secret: "abc123def"},
		{name: "url_k", in: "GET https://cdn.example.com/file?k=secretkval", secret: "secretkval"},
	}
	for _, tc := range secretCases {
		got := SanitizeLogText(tc.in)
		if strings.Contains(got, tc.secret) {
			t.Fatalf("%s 敏感凭据未脱敏: %s", tc.name, got)
		}
		if !strings.Contains(got, "***") {
			t.Fatalf("%s 脱敏结果缺少 *** 占位: %s", tc.name, got)
		}
	}
}

func TestPipePluginOutput_OversizedLineTruncatesWithoutStoppingPipe(t *testing.T) {
	sink := &memoryPluginLogSink{}
	hugeLine := strings.Repeat("x", maxPluginLogLineBytes+32*1024)
	followUp := `{"level":"INFO","msg":"after oversized line ok=true","fields":{"site":"demo","cookie":"secret_cookie_val"}}`
	input := hugeLine + "\n" + followUp + "\n"

	pipePluginOutput("AutoSignIn", "stdout", "INFO", strings.NewReader(input), sink)

	if len(sink.logs) != 2 {
		t.Fatalf("期望捕获 2 条日志（超长截断行 + 后续正常 JSONL 行），实际 %d 条", len(sink.logs))
	}
	if !strings.HasSuffix(sink.logs[0].msg, "...(truncated)") {
		t.Fatalf("超长日志未追加截断后缀: len=%d", len(sink.logs[0].msg))
	}
	if sink.logs[1].msg != "after oversized line ok=true" {
		t.Fatalf("后续 JSONL 日志解析异常: %q", sink.logs[1].msg)
	}
	if sink.logs[1].fields["cookie"] != "***" {
		t.Fatalf("JSONL 敏感字段未脱敏: %+v", sink.logs[1].fields)
	}
}
