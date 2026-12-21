package api

import (
	"encoding/json"
	"reflect"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
)

// openAPISchema 表示 OpenAPI 3.0.3 Schema Object。
type openAPISchema map[string]any

// openAPISchemaBuilder 基于 Go 标准库 reflect 将真实结构体零依赖映射为 OpenAPI 3.0.3 Schema，
// 自动展开匿名嵌入字段、识别 json tag 与弹性标量类型，并内置循环引用防死循环保护。
type openAPISchemaBuilder struct {
	defs     map[string]openAPISchema
	typeName map[reflect.Type]string
	usedName map[string]reflect.Type
}

func newOpenAPISchemaBuilder() *openAPISchemaBuilder {
	return &openAPISchemaBuilder{
		defs:     make(map[string]openAPISchema),
		typeName: make(map[reflect.Type]string),
		usedName: make(map[string]reflect.Type),
	}
}

var (
	timeType       = reflect.TypeOf(time.Time{})
	rawMessageType = reflect.TypeOf(json.RawMessage{})
)

// Ref 为给定 Go 类型生成 Schema（具名 struct 注册进 components.schemas 并返回 $ref）。
func (b *openAPISchemaBuilder) Ref(sample any) openAPISchema {
	if sample == nil {
		return openAPISchema{}
	}
	return b.schemaForType(reflect.TypeOf(sample))
}

// Register 显式将某个具名 struct 注册进 components.schemas 并返回组件名。
func (b *openAPISchemaBuilder) Register(sample any) string {
	if sample == nil {
		return ""
	}
	t := reflect.TypeOf(sample)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	_ = b.schemaForType(t)
	return b.typeName[t]
}

// RegisterWithRequired 注册结构体并附加指定的必填字段列表（按字母序稳定排序）。
func (b *openAPISchemaBuilder) RegisterWithRequired(sample any, requiredFields []string, fieldDescs map[string]string) openAPISchema {
	ref := b.Ref(sample)
	t := reflect.TypeOf(sample)
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	name := b.typeName[t]
	if name == "" {
		return ref
	}
	def, ok := b.defs[name]
	if !ok {
		return ref
	}
	if len(requiredFields) > 0 {
		req := make([]string, 0, len(requiredFields))
		seen := make(map[string]struct{}, len(requiredFields))
		for _, f := range requiredFields {
			f = strings.TrimSpace(f)
			if f == "" {
				continue
			}
			if _, dup := seen[f]; dup {
				continue
			}
			seen[f] = struct{}{}
			req = append(req, f)
		}
		sort.Strings(req)
		if len(req) > 0 {
			def["required"] = req
		}
	}
	if len(fieldDescs) > 0 {
		if props, ok := def["properties"].(map[string]any); ok {
			for k, desc := range fieldDescs {
				if prop, exists := props[k].(openAPISchema); exists && desc != "" {
					if _, isRef := prop["$ref"]; !isRef {
						prop["description"] = desc
					}
				}
			}
		}
	}
	return ref
}

func (b *openAPISchemaBuilder) schemaForType(t reflect.Type) openAPISchema {
	if t == nil {
		return openAPISchema{}
	}
	if t.Kind() == reflect.Pointer {
		inner := b.schemaForType(t.Elem())
		if _, isRef := inner["$ref"]; isRef {
			return inner
		}
		cloned := cloneOpenAPISchema(inner)
		cloned["nullable"] = true
		return cloned
	}

	if t == timeType {
		return openAPISchema{"type": "string", "format": "date-time"}
	}
	if t == rawMessageType {
		return openAPISchema{}
	}

	switch t.Kind() {
	case reflect.Bool:
		return openAPISchema{"type": "boolean"}
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32:
		return openAPISchema{"type": "integer", "format": "int32"}
	case reflect.Int64:
		return openAPISchema{"type": "integer", "format": "int64"}
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32:
		return openAPISchema{"type": "integer", "format": "int32", "minimum": 0}
	case reflect.Uint64, reflect.Uintptr:
		return openAPISchema{"type": "integer", "format": "int64", "minimum": 0}
	case reflect.Float32, reflect.Float64:
		return openAPISchema{"type": "number"}
	case reflect.String:
		return openAPISchema{"type": "string"}
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			return openAPISchema{"type": "string", "format": "byte"}
		}
		return openAPISchema{
			"type":  "array",
			"items": b.schemaForType(t.Elem()),
		}
	case reflect.Array:
		return openAPISchema{
			"type":     "array",
			"items":    b.schemaForType(t.Elem()),
			"minItems": t.Len(),
			"maxItems": t.Len(),
		}
	case reflect.Map:
		if t.Elem().Kind() == reflect.Interface {
			return openAPISchema{
				"type":                 "object",
				"additionalProperties": true,
			}
		}
		return openAPISchema{
			"type":                 "object",
			"additionalProperties": b.schemaForType(t.Elem()),
		}
	case reflect.Interface:
		return openAPISchema{}
	case reflect.Struct:
		if t.Name() != "" {
			if name, ok := b.typeName[t]; ok {
				return openAPISchema{"$ref": "#/components/schemas/" + name}
			}
			name := b.allocSchemaName(t)
			// 先登记名称再展开字段，彻底杜绝自引用/互引用结构体的无限递归
			b.typeName[t] = name
			b.defs[name] = openAPISchema{"type": "object"}
			b.defs[name] = b.buildStructObject(t)
			return openAPISchema{"$ref": "#/components/schemas/" + name}
		}
		return b.buildStructObject(t)
	default:
		return openAPISchema{}
	}
}

func (b *openAPISchemaBuilder) buildStructObject(t reflect.Type) openAPISchema {
	props := make(map[string]any)
	b.collectStructProperties(t, props, make(map[reflect.Type]bool))
	out := openAPISchema{
		"type":       "object",
		"properties": props,
	}
	return out
}

func (b *openAPISchemaBuilder) collectStructProperties(t reflect.Type, props map[string]any, visited map[reflect.Type]bool) {
	if visited[t] {
		return
	}
	visited[t] = true

	// 第一轮收集显式字段（优先于匿名嵌入同名字段，对齐 encoding/json 规则）
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		jsonName, skip := parseJSONTagName(f)
		if skip {
			continue
		}
		if f.Anonymous && f.Tag.Get("json") == "" {
			continue
		}
		props[jsonName] = b.schemaForType(f.Type)
	}

	// 第二轮展开匿名嵌入结构体（仅补充尚未被外层覆盖的字段）
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() || !f.Anonymous || f.Tag.Get("json") != "" {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct || ft == timeType {
			continue
		}
		embeddedProps := make(map[string]any)
		b.collectStructProperties(ft, embeddedProps, visited)
		for k, v := range embeddedProps {
			if _, exists := props[k]; !exists {
				props[k] = v
			}
		}
	}
}

func parseJSONTagName(f reflect.StructField) (name string, skip bool) {
	tag := f.Tag.Get("json")
	if tag == "-" {
		return "", true
	}
	if tag == "" {
		return f.Name, false
	}
	parts := strings.Split(tag, ",")
	if parts[0] == "-" && len(parts) == 1 {
		return "", true
	}
	if parts[0] == "" {
		return f.Name, false
	}
	return parts[0], false
}

func (b *openAPISchemaBuilder) allocSchemaName(t reflect.Type) string {
	base := exportSchemaName(t.Name())
	if base == "" {
		base = "AnonymousObject"
	}
	if existing, taken := b.usedName[base]; !taken || existing == t {
		b.usedName[base] = t
		return base
	}
	pkg := t.PkgPath()
	if idx := strings.LastIndex(pkg, "/"); idx >= 0 {
		pkg = pkg[idx+1:]
	}
	candidate := exportSchemaName(pkg) + base
	if existing, taken := b.usedName[candidate]; !taken || existing == t {
		b.usedName[candidate] = t
		return candidate
	}
	for i := 2; ; i++ {
		numbered := candidate + string(rune('0'+i))
		if i >= 10 {
			numbered = candidate + "_" + strings.Repeat("x", i-9)
		}
		if existing, taken := b.usedName[numbered]; !taken || existing == t {
			b.usedName[numbered] = t
			return numbered
		}
	}
}

func exportSchemaName(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	runes := []rune(name)
	runes[0] = unicode.ToUpper(runes[0])
	return string(runes)
}

func cloneOpenAPISchema(src openAPISchema) openAPISchema {
	dst := make(openAPISchema, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

// ==================== OpenAPI 契约辅助结构体（零漂移嵌入真实领域模型） ====================

// openAPIErrorResponse 对齐 writeDetailError 输出的统一错误载荷。
type openAPIErrorResponse struct {
	Success bool   `json:"success"`
	Detail  string `json:"detail"`
	Message string `json:"message"`
}

// openAPIHealthzResponse 对齐 GET /healthz 输出结构。
type openAPIHealthzResponse struct {
	Status  string `json:"status"`
	Version string `json:"version"`
}

// openAPILoginTokenResponse 对齐 POST /api/v1/login/access-token 登录响应结构。
type openAPILoginTokenResponse struct {
	AccessToken string   `json:"access_token"`
	TokenType   string   `json:"token_type"`
	SuperUser   bool     `json:"super_user"`
	UserID      int64    `json:"user_id"`
	UserName    string   `json:"user_name"`
	Avatar      string   `json:"avatar,omitempty"`
	Level       int      `json:"level"`
	Permissions []string `json:"permissions,omitempty"`
}

// openAPISubscribePayload 嵌入真实 chain.SubscribeRecord 并补充 decodeSubscribeRecordWithMask 解析的顶层 skip_notify 字段。
type openAPISubscribePayload struct {
	chain.SubscribeRecord
	SkipNotify bool `json:"skip_notify,omitempty"`
}

// openAPISubscribeStatusRequest 对齐 PUT /api/v1/subscribe/status/{id} 请求体。
type openAPISubscribeStatusRequest struct {
	State string `json:"state"`
}

// openAPISubscribeBatchSearchRequest 对齐 POST /api/v1/subscribe/batch-search 请求体。
type openAPISubscribeBatchSearchRequest struct {
	IDs []int64 `json:"ids"`
}

// openAPIHistoryTransferListData 对齐 GET /api/v1/history/transfer 响应 data 结构。
type openAPIHistoryTransferListData struct {
	List  []transferHistoryAPIItem `json:"list"`
	Total int64                    `json:"total"`
}
