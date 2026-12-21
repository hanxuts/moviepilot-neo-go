package metainfo

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

const maxCategoryRangeSpan = 1000

// CategoryRule 描述单个二级分类及其多维度匹配条件（保序存储）。
type CategoryRule struct {
	Name       string            `json:"name"`
	Conditions map[string]string `json:"conditions,omitempty"`
}

// CategoryConfig 描述 category.yaml 的有序电影/剧集二级分类策略。
type CategoryConfig struct {
	Movie []CategoryRule `json:"movie"`
	TV    []CategoryRule `json:"tv"`
}

// CategoryMatcher 负责加载、校验、原子保存并执行 category.yaml 多维度二级分类。
type CategoryMatcher struct {
	mu       sync.RWMutex
	filePath string
	rawYAML  string
	config   CategoryConfig
}

// NewCategoryMatcherFromYAML 从 YAML 原文构造二级分类器。
func NewCategoryMatcherFromYAML(rawYAML string) (*CategoryMatcher, error) {
	cfg, err := ParseCategoryYAML(rawYAML)
	if err != nil {
		return nil, err
	}
	return &CategoryMatcher{
		rawYAML: rawYAML,
		config:  cfg,
	}, nil
}

// NewCategoryMatcherFromFile 从文件路径加载二级分类策略（若不存在且提供默认模板原文，则自动初始化落盘）。
func NewCategoryMatcherFromFile(filePath string, defaultYAML string) (*CategoryMatcher, error) {
	m := &CategoryMatcher{filePath: filePath}
	data, err := os.ReadFile(filePath)
	if err != nil {
		if os.IsNotExist(err) && defaultYAML != "" {
			if werr := atomicWriteWithBackup(filePath, []byte(defaultYAML)); werr != nil {
				return nil, werr
			}
			data = []byte(defaultYAML)
		} else {
			return nil, err
		}
	}
	cfg, err := ParseCategoryYAML(string(data))
	if err != nil {
		return nil, err
	}
	m.rawYAML = string(data)
	m.config = cfg
	return m, nil
}

// ParseCategoryYAML 使用 yaml.Node 严格保序解析并深度校验 movie / tv 二级分类定义。
func ParseCategoryYAML(raw string) (CategoryConfig, error) {
	if strings.TrimSpace(raw) == "" {
		return CategoryConfig{}, fmt.Errorf("category.yaml 内容不能为空")
	}
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(raw), &doc); err != nil {
		return CategoryConfig{}, fmt.Errorf("解析 category.yaml 失败: %w", err)
	}
	if len(doc.Content) == 0 {
		return CategoryConfig{}, fmt.Errorf("category.yaml 内容为空或不包含有效映射")
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return CategoryConfig{}, fmt.Errorf("category.yaml 顶层必须为 YAML 映射")
	}
	var cfg CategoryConfig
	hasMovieOrTV := false
	for i := 0; i+1 < len(root.Content); i += 2 {
		keyNode := root.Content[i]
		val := root.Content[i+1]
		if keyNode.Kind != yaml.ScalarNode {
			return CategoryConfig{}, fmt.Errorf("category.yaml 顶层键必须为标量字符串")
		}
		key := strings.TrimSpace(keyNode.Value)
		switch key {
		case "movie":
			hasMovieOrTV = true
			rules, err := parseOrderedCategorySectionStrict("movie", val)
			if err != nil {
				return CategoryConfig{}, err
			}
			cfg.Movie = rules
		case "tv":
			hasMovieOrTV = true
			rules, err := parseOrderedCategorySectionStrict("tv", val)
			if err != nil {
				return CategoryConfig{}, err
			}
			cfg.TV = rules
		default:
			return CategoryConfig{}, fmt.Errorf("category.yaml 包含不支持的顶层键 %q（仅允许 movie 和 tv）", key)
		}
	}
	if !hasMovieOrTV {
		return CategoryConfig{}, fmt.Errorf("category.yaml 顶层必须至少包含 movie 或 tv 节点")
	}
	if len(cfg.Movie)+len(cfg.TV) == 0 {
		return CategoryConfig{}, fmt.Errorf("category.yaml 至少需要定义 1 个二级分类")
	}
	return cfg, nil
}

func isValidCategoryConditionKey(k string) bool {
	if k == "" {
		return false
	}
	for i := 0; i < len(k); i++ {
		c := k[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if i == 0 && !isAlpha {
			return false
		}
		if !isAlpha && !isDigit && c != '_' {
			return false
		}
	}
	return true
}

func parseOrderedCategorySectionStrict(section string, node *yaml.Node) ([]CategoryRule, error) {
	if node == nil || node.Kind != yaml.MappingNode {
		return nil, fmt.Errorf("category.yaml 中 %q 节点值必须为 YAML 映射", section)
	}
	rules := make([]CategoryRule, 0, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		nameNode := node.Content[i]
		condNode := node.Content[i+1]
		if nameNode.Kind != yaml.ScalarNode {
			return nil, fmt.Errorf("category.yaml 中 %s 下的二级分类名称必须为字符串", section)
		}
		name := strings.TrimSpace(nameNode.Value)
		if name == "" {
			return nil, fmt.Errorf("category.yaml 中 %s 下的二级分类名称不能为空", section)
		}
		if strings.ContainsAny(name, `/\`) || name == "." || name == ".." {
			return nil, fmt.Errorf("category.yaml 中二级分类名称 %q 包含非法路径字符", name)
		}
		rule := CategoryRule{Name: name}
		switch {
		case condNode == nil || (condNode.Kind == yaml.ScalarNode && condNode.Tag == "!!null"):
			// 空条件兜底分类（如 外语电影: / 外语电影: null / 外语电影: ~）
		case condNode.Kind == yaml.MappingNode:
			if len(condNode.Content) > 0 {
				rule.Conditions = make(map[string]string, len(condNode.Content)/2)
				for j := 0; j+1 < len(condNode.Content); j += 2 {
					ckNode := condNode.Content[j]
					cvNode := condNode.Content[j+1]
					if ckNode.Kind != yaml.ScalarNode {
						return nil, fmt.Errorf("二级分类 %q 的条件键必须为字符串", name)
					}
					ck := strings.TrimSpace(ckNode.Value)
					if !isValidCategoryConditionKey(ck) {
						return nil, fmt.Errorf("二级分类 %q 包含非法的条件键 %q", name, ck)
					}
					if cvNode == nil || (cvNode.Kind != yaml.ScalarNode && cvNode.Kind != yaml.SequenceNode) {
						return nil, fmt.Errorf("二级分类 %q 条件 %q 的值必须为字符串/标量或列表", name, ck)
					}
					if cvNode.Kind == yaml.SequenceNode {
						for _, ch := range cvNode.Content {
							if ch.Kind != yaml.ScalarNode {
								return nil, fmt.Errorf("二级分类 %q 条件 %q 的列表元素必须为标量", name, ck)
							}
						}
					}
					rule.Conditions[ck] = formatYAMLValue(cvNode)
				}
			}
		default:
			return nil, fmt.Errorf("二级分类 %q 的条件定义必须为 YAML 映射（或留空作为兜底分类）", name)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}

func formatYAMLValue(node *yaml.Node) string {
	if node == nil {
		return ""
	}
	switch node.Kind {
	case yaml.SequenceNode:
		var items []string
		for _, ch := range node.Content {
			if v := strings.TrimSpace(ch.Value); v != "" {
				items = append(items, v)
			}
		}
		return strings.Join(items, ",")
	default:
		return strings.TrimSpace(node.Value)
	}
}

// Config 返回当前只读分类配置快照。
func (m *CategoryMatcher) Config() CategoryConfig {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.config
}

// RawYAML 返回当前 YAML 原文（保留注释）。
func (m *CategoryMatcher) RawYAML() string {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.rawYAML
}

// SaveRawYAML 校验、原子保存并热重载 category.yaml（写入前备份 .bak）。
func (m *CategoryMatcher) SaveRawYAML(raw string) error {
	cfg, err := ParseCategoryYAML(raw)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.filePath != "" {
		if err := atomicWriteWithBackup(m.filePath, []byte(raw)); err != nil {
			return err
		}
	}
	m.rawYAML = raw
	m.config = cfg
	return nil
}

func atomicWriteWithBackup(filePath string, data []byte) error {
	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if old, err := os.ReadFile(filePath); err == nil {
		_ = os.WriteFile(filePath+".bak", old, 0o644)
	}
	tmp := filePath + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filePath)
}

// Match 根据媒体类型与 TMDB 信息字典匹配首个命中的二级分类目录名。
func (m *CategoryMatcher) Match(mediaType domain.MediaType, tmdbInfo map[string]any) string {
	if m == nil || len(tmdbInfo) == 0 {
		return ""
	}
	m.mu.RLock()
	var rules []CategoryRule
	switch mediaType {
	case domain.MediaTypeMovie:
		rules = m.config.Movie
	case domain.MediaTypeTV:
		rules = m.config.TV
	default:
		m.mu.RUnlock()
		return ""
	}
	m.mu.RUnlock()
	return matchCategoryRules(rules, tmdbInfo)
}

// MatchMediaInfo 直接基于 domain.MediaInfo 匹配二级分类目录名。
func (m *CategoryMatcher) MatchMediaInfo(info *domain.MediaInfo) string {
	if m == nil || info == nil {
		return ""
	}
	dict := make(map[string]any, 8)
	for k, v := range info.Extra {
		dict[k] = v
	}
	if info.OriginalLanguage != "" {
		dict["original_language"] = info.OriginalLanguage
	}
	if info.ReleaseDate != "" {
		dict["release_date"] = info.ReleaseDate
		dict["first_air_date"] = info.ReleaseDate
	} else if info.Year != "" {
		dict["release_date"] = info.Year
		dict["first_air_date"] = info.Year
	}
	if len(info.OriginCountry) > 0 {
		if dict["origin_country"] == nil {
			dict["origin_country"] = info.OriginCountry
		}
		if dict["production_countries"] == nil {
			dict["production_countries"] = info.OriginCountry
		}
	}
	if len(info.GenreIDs) > 0 {
		dict["genre_ids"] = info.GenreIDs
	} else if len(info.Genres) > 0 && dict["genre_ids"] == nil {
		dict["genre_ids"] = info.Genres
	}
	return m.Match(info.Type, dict)
}

func matchCategoryRules(rules []CategoryRule, info map[string]any) string {
	for _, rule := range rules {
		if len(rule.Conditions) == 0 {
			// 空条件为默认兜底分类（如 外语电影 / 欧美剧）
			return rule.Name
		}
		matchedAll := true
		for attr, condExpr := range rule.Conditions {
			includes, excludes := parseCategoryRuleValues(condExpr)
			actuals := extractCategoryAttrValues(attr, info)
			if len(actuals) == 0 {
				// 有正向条件但字段缺失 -> 不匹配
				if len(includes) > 0 {
					matchedAll = false
					break
				}
				continue
			}
			// 任一实际值命中排除列表则淘汰
			excluded := false
			for _, act := range actuals {
				if containsUpper(excludes, act) {
					excluded = true
					break
				}
			}
			if excluded {
				matchedAll = false
				break
			}
			// 若配置了正向值，至少有一个实际值命中
			if len(includes) > 0 {
				hit := false
				for _, act := range actuals {
					if containsUpper(includes, act) {
						hit = true
						break
					}
				}
				if !hit {
					matchedAll = false
					break
				}
			}
		}
		if matchedAll {
			return rule.Name
		}
	}
	return ""
}

func parseCategoryRuleValues(expr string) (includes []string, excludes []string) {
	trimmedExpr := strings.TrimSpace(expr)
	// MoviePilot 兼容语法：整体以 `!` 开头（如 `!zh,cn,bo,za`）表示排除列表中的所有项
	wholeNeg := strings.HasPrefix(trimmedExpr, "!")
	if wholeNeg {
		trimmedExpr = strings.TrimSpace(trimmedExpr[1:])
	}
	for _, raw := range strings.Split(trimmedExpr, ",") {
		tok := strings.TrimSpace(raw)
		if tok == "" {
			continue
		}
		isNeg := wholeNeg
		if strings.HasPrefix(tok, "!") {
			isNeg = true
			tok = strings.TrimSpace(tok[1:])
		}
		if tok == "" {
			continue
		}
		// 支持年份/数字区间 YYYY-YYYY（受 maxCategoryRangeSpan 保护）
		var expanded []string
		if parts := strings.Split(tok, "-"); len(parts) == 2 && isAllASCIIDigits(strings.TrimSpace(parts[0])) && isAllASCIIDigits(strings.TrimSpace(parts[1])) {
			b, _ := strconv.Atoi(strings.TrimSpace(parts[0]))
			e, _ := strconv.Atoi(strings.TrimSpace(parts[1]))
			if e >= b && e-b <= maxCategoryRangeSpan {
				for v := b; v <= e; v++ {
					expanded = append(expanded, strconv.Itoa(v))
				}
			} else {
				expanded = append(expanded, strings.ToUpper(tok))
			}
		} else {
			expanded = append(expanded, strings.ToUpper(tok))
		}
		if isNeg {
			excludes = append(excludes, expanded...)
		} else {
			includes = append(includes, expanded...)
		}
	}
	return includes, excludes
}

func extractCategoryAttrValues(attr string, info map[string]any) []string {
	var raw any
	if attr == "release_year" {
		raw = info["release_date"]
		if raw == nil || fmt.Sprint(raw) == "" {
			raw = info["first_air_date"]
		}
		if raw != nil {
			s := strings.TrimSpace(fmt.Sprint(raw))
			if len(s) >= 4 {
				return []string{strings.ToUpper(s[:4])}
			}
		}
		return nil
	}
	raw = info[attr]
	if raw == nil {
		return nil
	}
	switch v := raw.(type) {
	case bool:
		if v {
			return []string{"TRUE"}
		}
		return []string{"FALSE"}
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return nil
		}
		return []string{strings.ToUpper(s)}
	case []string:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, strings.ToUpper(s))
			}
		}
		return out
	case []int:
		out := make([]string, 0, len(v))
		for _, item := range v {
			out = append(out, strconv.Itoa(item))
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if item == nil {
				continue
			}
			if attr == "production_countries" {
				if mp, ok := item.(map[string]any); ok {
					if iso := strings.TrimSpace(fmt.Sprint(mp["iso_3166_1"])); iso != "" && iso != "<nil>" {
						out = append(out, strings.ToUpper(iso))
					}
					continue
				}
			}
			if s := strings.TrimSpace(fmt.Sprint(item)); s != "" {
				out = append(out, strings.ToUpper(s))
			}
		}
		return out
	default:
		s := strings.TrimSpace(fmt.Sprint(v))
		if s == "" {
			return nil
		}
		return []string{strings.ToUpper(s)}
	}
}

func containsUpper(list []string, target string) bool {
	for _, x := range list {
		if x == target {
			return true
		}
	}
	return false
}
