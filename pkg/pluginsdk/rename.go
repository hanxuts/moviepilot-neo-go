package pluginsdk

import (
	"regexp"
	"strings"
)

var (
	reControlChars  = regexp.MustCompile(`[\x01-\x1f\x7f]+`)
	reMultiSpace    = regexp.MustCompile(`\s{2,}`)
	reAudioDTSColon = regexp.MustCompile(`(?i)\bDTS:X\b`)

	illegalFilenameCharReplacer = strings.NewReplacer(
		"?", " ",
		"*", " ",
		"<", " ",
		">", " ",
		"|", " ",
		`"`, " ",
	)

	// singleSegmentRenameFields 定义必须清洗路径分隔符（`/`、`\`）的单段重命名上下文字段白名单。
	singleSegmentRenameFields = map[string]struct{}{
		"title": {}, "en_title": {}, "original_title": {}, "original_name": {}, "title_year": {},
		"name": {}, "en_name": {}, "episode_title": {}, "part": {},
		"customization": {}, "variant": {}, "releaseGroup": {}, "webSource": {},
		"audioCodec": {}, "edition": {}, "wordRewrittenName": {}, "org_string": {},
	}

	// strictPathRenameFields 定义除 `/`、`\` 外还需剥离 `..` 的严格单段字段。
	strictPathRenameFields = map[string]struct{}{
		"variant": {}, "customization": {}, "part": {},
	}
)

// IsSingleSegmentRenameField 判断字段名是否属于单段重命名清洗白名单。
func IsSingleSegmentRenameField(key string) bool {
	_, ok := singleSegmentRenameFields[key]
	return ok
}

// IsStrictPathRenameField 判断字段名是否属于严格路径清洗白名单（额外剥离 `..`）。
func IsStrictPathRenameField(key string) bool {
	_, ok := strictPathRenameFields[key]
	return ok
}

// SanitizeControlChars 移除空字节与 ASCII 控制字符，并裁剪首尾空白。
func SanitizeControlChars(s string) string {
	s = strings.ReplaceAll(s, "\x00", "")
	s = reControlChars.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// SanitizeIllegalColon 将 `DTS:X` 规范化为 `DTS-X`，并将残余半角冒号转为全角冒号 `：` 以兼容 SMB/Windows 文件名。
func SanitizeIllegalColon(s string) string {
	if !strings.ContainsRune(s, ':') {
		return s
	}
	s = reAudioDTSColon.ReplaceAllString(s, "DTS-X")
	return strings.ReplaceAll(s, ":", "：")
}

// SanitizeIllegalFilenameChars 清洗 Windows/SMB/云盘非法文件名字符：
// 先将 `DTS:X` 规范为 `DTS-X` 并将半角冒号转为全角冒号 `：`，再将 `? * < > | "` 替换为空格并折叠连续空格。
func SanitizeIllegalFilenameChars(s string) string {
	cleaned := SanitizeIllegalColon(s)
	cleaned = illegalFilenameCharReplacer.Replace(cleaned)
	return strings.TrimSpace(reMultiSpace.ReplaceAllString(cleaned, " "))
}

// SanitizeSingleSegment 对单段文件名/目录名字段执行统一清洗（控制字符、`/` 与 `\` 转空格、冒号转全角、`? * < > | "` 转空格、折叠多空格）。
func SanitizeSingleSegment(s string) string {
	cleaned := SanitizeControlChars(s)
	cleaned = strings.NewReplacer("/", " ", `\`, " ").Replace(cleaned)
	return SanitizeIllegalFilenameChars(cleaned)
}

// SanitizeRenameField 按重命名上下文字段名执行对应口径的清洗。
func SanitizeRenameField(key, value string) string {
	cleaned := SanitizeControlChars(value)
	if _, isStrict := strictPathRenameFields[key]; isStrict {
		cleaned = strings.NewReplacer("/", " ", `\`, " ", "..", "").Replace(cleaned)
		return SanitizeIllegalFilenameChars(cleaned)
	}
	if _, isSingle := singleSegmentRenameFields[key]; isSingle {
		cleaned = strings.NewReplacer("/", " ", `\`, " ").Replace(cleaned)
		return SanitizeIllegalFilenameChars(cleaned)
	}
	return SanitizeIllegalFilenameChars(cleaned)
}

// SanitizeRenameDict 过滤 `_` 前缀内部键，并对重命名上下文中的字符串字段执行单段安全清洗，
// 供宿主模板渲染与重命名插件（如 SmartRename）共同作为唯一真相源使用。
func SanitizeRenameDict(dict map[string]any) map[string]any {
	out := make(map[string]any, len(dict))
	for k, v := range dict {
		if strings.HasPrefix(k, "_") {
			continue
		}
		if s, ok := v.(string); ok {
			out[k] = SanitizeRenameField(k, s)
		} else {
			out[k] = v
		}
	}
	return out
}
