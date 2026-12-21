package indexer

import (
	"bytes"
	"io"
	"mime"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/html/charset"
)

var (
	reContentTypeCharset = regexp.MustCompile(`(?i)\bcharset\s*=\s*["']?([a-z0-9._-]+)`)
	reXMLDeclEncoding    = regexp.MustCompile(`(?i)<\?xml\b[^>]*\bencoding\s*=\s*["']([a-z0-9._-]+)["']`)
	reHTMLMetaCharset    = regexp.MustCompile(`(?is)<meta\b[^>]*(?:\bcharset\s*=\s*["']?\s*([a-z0-9._-]+)|\bcontent\s*=\s*["'][^"']*\bcharset\s*=\s*([a-z0-9._-]+))`)
)

func isUTF8CharsetLabel(label string) bool {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8", "unicode-1-1-utf-8":
		return true
	default:
		return false
	}
}

// xmlCharsetReader 供 encoding/xml.Decoder.CharsetReader 回调，支持 GBK / GB18030 / Big5 等非 UTF-8 XML 声明转码。
func xmlCharsetReader(label string, input io.Reader) (io.Reader, error) {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" || isUTF8CharsetLabel(trimmed) {
		return input, nil
	}
	return charset.NewReaderLabel(trimmed, input)
}

func extractCharsetFromContentType(contentType string) string {
	ct := strings.TrimSpace(contentType)
	if ct == "" {
		return ""
	}
	if _, params, err := mime.ParseMediaType(ct); err == nil {
		if cs := strings.TrimSpace(params["charset"]); cs != "" {
			return cs
		}
	}
	if m := reContentTypeCharset.FindStringSubmatch(ct); len(m) > 1 {
		return strings.TrimSpace(m[1])
	}
	return ""
}

func extractXMLDeclaredEncoding(raw []byte) string {
	head := raw
	if len(head) > 512 {
		head = head[:512]
	}
	if m := reXMLDeclEncoding.FindSubmatch(head); len(m) > 1 {
		return strings.TrimSpace(string(m[1]))
	}
	return ""
}

func rewriteXMLDeclEncodingUTF8(raw []byte) []byte {
	headLen := len(raw)
	if headLen > 512 {
		headLen = 512
	}
	loc := reXMLDeclEncoding.FindSubmatchIndex(raw[:headLen])
	if len(loc) < 4 {
		return raw
	}
	out := make([]byte, 0, len(raw)+8)
	out = append(out, raw[:loc[2]]...)
	out = append(out, []byte("UTF-8")...)
	out = append(out, raw[loc[3]:]...)
	return out
}

func extractHTMLMetaCharset(raw []byte) string {
	if _, name, certain := charset.DetermineEncoding(raw, ""); certain && strings.TrimSpace(name) != "" {
		return strings.TrimSpace(name)
	}
	head := raw
	if len(head) > 4096 {
		head = head[:4096]
	}
	if m := reHTMLMetaCharset.FindSubmatch(head); len(m) > 2 {
		if len(m[1]) > 0 {
			return strings.TrimSpace(string(m[1]))
		}
		if len(m[2]) > 0 {
			return strings.TrimSpace(string(m[2]))
		}
	}
	return ""
}

func decodeBytesWithCharsetLabel(raw []byte, label string) ([]byte, bool) {
	trimmed := strings.TrimSpace(label)
	if trimmed == "" || isUTF8CharsetLabel(trimmed) {
		return raw, false
	}
	r, err := charset.NewReaderLabel(trimmed, bytes.NewReader(raw))
	if err != nil {
		return raw, false
	}
	decoded, err := io.ReadAll(r)
	if err != nil {
		return raw, false
	}
	return decoded, true
}

func stripOrDecodeBOM(raw []byte) ([]byte, bool) {
	if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
		return raw[3:], true
	}
	if bytes.HasPrefix(raw, []byte{0xFE, 0xFF}) {
		if decoded, ok := decodeBytesWithCharsetLabel(raw, "utf-16be"); ok {
			return bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}), true
		}
	}
	if bytes.HasPrefix(raw, []byte{0xFF, 0xFE}) {
		if decoded, ok := decodeBytesWithCharsetLabel(raw, "utf-16le"); ok {
			return bytes.TrimPrefix(decoded, []byte{0xEF, 0xBB, 0xBF}), true
		}
	}
	return raw, false
}

func hasNonASCIIByte(raw []byte) bool {
	for _, b := range raw {
		if b >= 0x80 {
			return true
		}
	}
	return false
}

func containsUTF8CJK(raw []byte) bool {
	for i := 0; i < len(raw); {
		r, size := utf8.DecodeRune(raw[i:])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		if (r >= 0x4E00 && r <= 0x9FFF) || (r >= 0x3400 && r <= 0x4DBF) || (r >= 0x3000 && r <= 0x303F) || (r >= 0xFF00 && r <= 0xFFEF) {
			return true
		}
		i += size
	}
	return false
}

// decodeXMLBytesToUTF8 将非 UTF-8 编码的 XML/RSS 字节流（依据 BOM、XML encoding 声明、HTTP Content-Type charset 或站点配置编码）
// 规范转码为 UTF-8，并同步重写 XML 声明中的 encoding 为 UTF-8 避免重复转码。
func decodeXMLBytesToUTF8(raw []byte, contentType, fallbackEncoding string) []byte {
	if len(raw) == 0 {
		return raw
	}
	if stripped, handled := stripOrDecodeBOM(raw); handled {
		return rewriteXMLDeclEncodingUTF8(stripped)
	}
	if xmlEnc := extractXMLDeclaredEncoding(raw); xmlEnc != "" {
		if isUTF8CharsetLabel(xmlEnc) {
			return raw
		}
		if decoded, ok := decodeBytesWithCharsetLabel(raw, xmlEnc); ok {
			return rewriteXMLDeclEncodingUTF8(decoded)
		}
	}
	if ctEnc := extractCharsetFromContentType(contentType); ctEnc != "" {
		if isUTF8CharsetLabel(ctEnc) {
			return raw
		}
		if decoded, ok := decodeBytesWithCharsetLabel(raw, ctEnc); ok {
			return rewriteXMLDeclEncodingUTF8(decoded)
		}
	}
	if !utf8.Valid(raw) {
		if fb := strings.TrimSpace(fallbackEncoding); fb != "" && !isUTF8CharsetLabel(fb) {
			if decoded, ok := decodeBytesWithCharsetLabel(raw, fb); ok {
				return rewriteXMLDeclEncodingUTF8(decoded)
			}
		}
		if decoded, ok := decodeBytesWithCharsetLabel(raw, "gb18030"); ok {
			return rewriteXMLDeclEncodingUTF8(decoded)
		}
	}
	return raw
}

// decodeHTMLBytesToUTF8 将非 UTF-8 编码的 HTML 字节流（依据 BOM、HTTP Content-Type charset、HTML <meta charset> 或站点配置编码）
// 规范转码为 UTF-8，同时防止对已转码或原本为合法 UTF-8 中文的文档二次转码。
func decodeHTMLBytesToUTF8(raw []byte, contentType, fallbackEncoding string) []byte {
	if len(raw) == 0 {
		return raw
	}
	if stripped, handled := stripOrDecodeBOM(raw); handled {
		return stripped
	}
	if ctEnc := extractCharsetFromContentType(contentType); ctEnc != "" {
		if !isUTF8CharsetLabel(ctEnc) {
			if decoded, ok := decodeBytesWithCharsetLabel(raw, ctEnc); ok {
				return decoded
			}
		} else if utf8.Valid(raw) {
			return raw
		}
	}
	if metaEnc := extractHTMLMetaCharset(raw); metaEnc != "" && !isUTF8CharsetLabel(metaEnc) {
		if !utf8.Valid(raw) || (hasNonASCIIByte(raw) && !containsUTF8CJK(raw)) {
			if decoded, ok := decodeBytesWithCharsetLabel(raw, metaEnc); ok {
				return decoded
			}
		}
	}
	if !utf8.Valid(raw) {
		if fb := strings.TrimSpace(fallbackEncoding); fb != "" && !isUTF8CharsetLabel(fb) {
			if decoded, ok := decodeBytesWithCharsetLabel(raw, fb); ok {
				return decoded
			}
		}
		if decoded, ok := decodeBytesWithCharsetLabel(raw, "gb18030"); ok {
			return decoded
		}
	}
	return raw
}
