package pluginhost

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

const maxPluginLogLineBytes = 256 * 1024

// 敏感字段正则脱敏表（对齐 NeoLog v2 深度脱敏规范，严禁凭据明文入日志，同时避免误伤 ok=/task=/streak= 等普通词尾）。
var sensitivePatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)\b(bearer\s+)[A-Za-z0-9._~+/=-]{6,}`),
	regexp.MustCompile(`(?i)\b((?:api_?key|passkey|token|access_token|refresh_token|password|passwd|new_password|secret|secret_key|x-emby-token|x-plugin-token|x-api-key|authorization|cookie|set-cookie|c_secure_[a-z0-9_]+|uid|seid|cid|kid)\s*[:=]\s*["']?)[^\s"',;&}]+`),
	regexp.MustCompile(`(?i)([?&](?:sign|k|t|key|corpsecret|token|apikey|api_key|passkey|secret|signature|x-emby-token|neo_sig)=)([^&\s"']+)`),
}

// SanitizeLogText 对插件输出文本执行敏感凭据脱敏。
func SanitizeLogText(text string) string {
	out := text
	for _, re := range sensitivePatterns {
		out = re.ReplaceAllString(out, `${1}***`)
	}
	return out
}

func sanitizeFields(fields map[string]any) map[string]any {
	if len(fields) == 0 {
		return nil
	}
	out := make(map[string]any, len(fields))
	for k, v := range fields {
		lk := strings.ToLower(k)
		if lk == "uid" || lk == "cid" || lk == "seid" || lk == "kid" ||
			strings.Contains(lk, "password") ||
			strings.Contains(lk, "passwd") ||
			strings.Contains(lk, "token") ||
			strings.Contains(lk, "cookie") ||
			strings.Contains(lk, "secret") ||
			strings.Contains(lk, "apikey") ||
			strings.Contains(lk, "api_key") ||
			strings.Contains(lk, "passkey") ||
			strings.Contains(lk, "authorization") {
			out[k] = "***"
			continue
		}
		if s, ok := v.(string); ok {
			out[k] = SanitizeLogText(s)
		} else {
			out[k] = v
		}
	}
	return out
}

// readBoundedLogLine 从 br 读取单行日志，超过 maxBytes 时安全截断并排空剩余字节至行尾，
// 防止超大单行输出触发 bufio.ErrTooLong 导致管道永久停读或子进程写阻塞。
func readBoundedLogLine(br *bufio.Reader, maxBytes int) (line string, truncated bool, eof bool, err error) {
	var buf bytes.Buffer
	for {
		chunk, isPrefix, rerr := br.ReadLine()
		if len(chunk) > 0 && !truncated {
			remain := maxBytes - buf.Len()
			if remain > 0 {
				if len(chunk) <= remain {
					buf.Write(chunk)
				} else {
					buf.Write(chunk[:remain])
					truncated = true
				}
			} else {
				truncated = true
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return buf.String(), truncated, true, nil
			}
			return buf.String(), truncated, false, rerr
		}
		if !isPrefix {
			return buf.String(), truncated, false, nil
		}
	}
}

// pipePluginOutput 持续读取子进程 stdout / stderr 并结构化汇入 NeoLog v2 专属板块 plugin:<id>。
func pipePluginOutput(pluginID string, streamName string, defaultLevel string, r io.Reader, sink LogSink) {
	if r == nil {
		return
	}
	scope := "plugin:" + pluginID
	br := bufio.NewReaderSize(r, 4096)
	for {
		text, truncated, eof, err := readBoundedLogLine(br, maxPluginLogLineBytes)
		raw := strings.TrimSpace(text)
		if raw != "" && sink != nil {
			// 优先尝试解析 pluginsdk 结构化 JSONL 行（被截断的超长行跳过 JSON 解析直接按纯文本落盘）
			if !truncated && strings.HasPrefix(raw, "{") && strings.HasSuffix(raw, "}") {
				var line pluginsdk.PluginLogLine
				if jerr := json.Unmarshal([]byte(raw), &line); jerr == nil && line.Msg != "" {
					lvl := strings.ToUpper(strings.TrimSpace(line.Level))
					if lvl == "" {
						lvl = defaultLevel
					}
					fields := sanitizeFields(line.Fields)
					if fields == nil {
						fields = map[string]any{}
					}
					fields["stream"] = streamName
					fields["plugin_id"] = pluginID
					sink.WritePluginLog(scope, lvl, SanitizeLogText(line.Msg), fields)
					goto nextLine
				}
			}
			if truncated {
				raw += "...(truncated)"
			}
			sink.WritePluginLog(scope, defaultLevel, SanitizeLogText(raw), map[string]any{
				"stream":    streamName,
				"plugin_id": pluginID,
			})
		}
	nextLine:
		if eof || err != nil {
			return
		}
	}
}
