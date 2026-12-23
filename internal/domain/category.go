package domain

import (
	"fmt"
	"strings"
)

// MaxCategoryPathDepth 限制二级分类相对路径的最大嵌套层级，防止异常深层目录结构。
const MaxCategoryPathDepth = 4

// ValidateCategoryPath 校验并规范化 category.yaml 与目录边界使用的二级分类名称。
// 允许单层分类名（如「华语电影」）及以 `/` 分隔的多级相对分类路径（如「电影/华语电影」「剧集/华语剧集」「剧集/亚洲/华语剧集」），
// 严格拒绝空值、控制字符（含 NUL）、反斜杠、前导/尾随斜杠、空段、段首尾空白、`.`/`..`/纯点号段、盘符冒号及其他非法路径字符。
func ValidateCategoryPath(raw string) (string, []string, error) {
	for _, r := range raw {
		if r < 0x20 || r == 0x7f {
			return "", nil, fmt.Errorf("二级分类名称 %q 包含非法控制字符", raw)
		}
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil, fmt.Errorf("二级分类名称不能为空")
	}
	if strings.ContainsRune(trimmed, '\\') {
		return "", nil, fmt.Errorf("二级分类名称 %q 不允许包含反斜杠 '\\'", trimmed)
	}
	if strings.HasPrefix(trimmed, "/") || strings.HasSuffix(trimmed, "/") {
		return "", nil, fmt.Errorf("二级分类名称 %q 不允许以 '/' 开头或结尾", trimmed)
	}

	rawSegs := strings.Split(trimmed, "/")
	if len(rawSegs) > MaxCategoryPathDepth {
		return "", nil, fmt.Errorf("二级分类名称 %q 嵌套层级超过上限(%d)", trimmed, MaxCategoryPathDepth)
	}

	segs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		if strings.TrimSpace(seg) == "" {
			return "", nil, fmt.Errorf("二级分类名称 %q 包含空路径段", trimmed)
		}
		if seg != strings.TrimSpace(seg) {
			return "", nil, fmt.Errorf("二级分类名称 %q 的路径段 %q 不允许包含首尾空白", trimmed, seg)
		}
		if seg == "." || seg == ".." || strings.Trim(seg, ".") == "" {
			return "", nil, fmt.Errorf("二级分类名称 %q 包含非法路径穿越段 %q", trimmed, seg)
		}
		if strings.ContainsAny(seg, `:*?"<>|`) {
			return "", nil, fmt.Errorf("二级分类名称 %q 包含非法路径字符", trimmed)
		}
		segs = append(segs, seg)
	}

	return strings.Join(segs, "/"), segs, nil
}

// SplitCategoryPath 校验并按 `/` 拆分为安全的相对目录段切片。
func SplitCategoryPath(raw string) ([]string, bool) {
	_, segs, err := ValidateCategoryPath(raw)
	if err != nil || len(segs) == 0 {
		return nil, false
	}
	return segs, true
}

// CategoryPathPrefixes 返回合法二级分类路径从浅到深的全部 POSIX 相对前缀目录。
// 例如 "剧集/华语剧集" -> ["剧集", "剧集/华语剧集"]；"华语电影" -> ["华语电影"]。
func CategoryPathPrefixes(raw string) ([]string, bool) {
	segs, ok := SplitCategoryPath(raw)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(segs))
	for i := range segs {
		out = append(out, strings.Join(segs[:i+1], "/"))
	}
	return out, true
}
