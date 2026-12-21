package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// SubscribeUpdatableFields 精确对齐 Python 版 subscribe_update 的 21 个允许修改字段白名单，
// 拒绝随意篡改内部状态、归属用户（username）或主键身份字段。
var SubscribeUpdatableFields = map[string]struct{}{
	"state":                 {},
	"quality":               {},
	"resolution":            {},
	"effect":                {},
	"include":               {},
	"exclude":               {},
	"filter_groups":         {},
	"sites":                 {},
	"best_version":          {},
	"best_version_full":     {},
	"include_variants":      {},
	"include_variant_types": {},
	"start_episode":         {},
	"total_episode":         {},
	"save_path":             {},
	"downloader":            {},
	"custom_words":          {},
	"keyword":               {},
	"episode_group":         {},
	"media_category":        {},
	"search_imdbid":         {},
}

// ErrPermissionDenied 表示当前主体无权调用目标工具/资源/提示词或访问他人数据（映射 HTTP 403 / JSON-RPC -32003）。
var ErrPermissionDenied = errors.New("权限不足")

// ErrInvalidArgument 表示工具入参校验不通过（映射 HTTP 400 / JSON-RPC -32602）。
var ErrInvalidArgument = errors.New("无效参数")

func invalidArg(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidArgument}, args...)...)
}

func permissionDenied(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrPermissionDenied}, args...)...)
}

type toolHandler func(ctx context.Context, args map[string]any, principal *Principal) (string, error)

type registeredTool struct {
	name          string
	aliases       []string
	description   string
	inputSchema   map[string]any
	annotations   ToolAnnotations
	adminOnly     bool
	requiredScope string
	handler       toolHandler
}

func (s *Server) registerAllTools() {
	tools := []*registeredTool{
		// 1. media_search
		{
			name:        "media_search",
			aliases:     []string{"media.search"},
			description: "按标题搜索电影、电视剧等媒体信息，返回候选列表（含 TMDB/豆瓣/Bangumi ID 与初步解析的 content_variant）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "搜索关键词，可含年份、季号，如「庆余年 第二季」"},
					"source": map[string]any{"type": "string", "description": "请求级搜索数据源，如 themoviedb/douban/bangumi，省略时使用系统设置"},
					"type":   map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "可选媒体类型筛选，省略时自动采用解析推断类型"},
				},
				"required": []string{"title"},
			},
			annotations:   ToolAnnotations{Title: "搜索媒体", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
			adminOnly:     false,
			requiredScope: ScopeRead,
			handler:       s.toolMediaSearch,
		},
		// 2. media_recognize
		{
			name:        "media_recognize",
			aliases:     []string{"media.recognize"},
			description: "识别种子名、副标题或文件路径，返回完整解析元数据（季集、分卷、content_variant、编码、制作组）与匹配媒体信息",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":    map[string]any{"type": "string", "description": "种子标题、发布名或文件路径"},
					"subtitle": map[string]any{"type": "string", "description": "可选副标题/描述"},
					"source":   map[string]any{"type": "string", "description": "可选识别数据源：themoviedb/douban/bangumi"},
				},
				"required": []string{"title"},
			},
			annotations:   ToolAnnotations{Title: "识别媒体", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
			adminOnly:     false,
			requiredScope: ScopeRead,
			handler:       s.toolMediaRecognize,
		},
		// 3. media_exists
		{
			name:        "media_exists",
			aliases:     []string{"media.exists"},
			description: "检查指定电影或剧集（及特定季）是否已入库 Emby/Jellyfin/Plex 媒体服务器并返回已存在集数",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "媒体标题（title 与 tmdbid 至少提供一个）"},
					"tmdbid": map[string]any{"type": "integer", "description": "TMDB ID"},
					"type":   map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "媒体类型"},
					"season": map[string]any{"type": "integer", "description": "季号（电视剧可选）"},
					"server": map[string]any{"type": "string", "description": "指定媒体服务器名称，省略查询全部"},
				},
			},
			annotations:   ToolAnnotations{Title: "检查媒体库库存", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     false,
			requiredScope: ScopeRead,
			handler:       s.toolMediaExists,
		},
		// 4. torrent_search
		{
			name:        "torrent_search",
			aliases:     []string{"torrent.search"},
			description: "在已配置的索引站点中搜索种子资源，返回体积、做种、促销、下载链接与 content_variant 变体标签",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":       map[string]any{"type": "string", "description": "按关键词搜索（与 tmdbid/doubanid/bangumiid 至少提供一个）"},
					"tmdbid":      map[string]any{"type": "integer", "description": "按 TMDB ID 精准搜索"},
					"doubanid":    map[string]any{"type": "string", "description": "按豆瓣 ID 搜索"},
					"bangumiid":   map[string]any{"type": "integer", "description": "按 Bangumi ID 搜索"},
					"type":        map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "媒体类型"},
					"season":      map[string]any{"type": "integer", "description": "指定季号（电视剧）"},
					"sites":       map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "限定站点 ID 列表"},
					"rule_groups": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "应用优先级规则组名称列表"},
					"limit":       map[string]any{"type": "integer", "default": 20, "minimum": 1, "maximum": 50, "description": "返回最大条数（1-50）"},
				},
			},
			annotations:   ToolAnnotations{Title: "搜索站点种子", ReadOnlyHint: true, IdempotentHint: true, OpenWorldHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolTorrentSearch,
		},
		// 5. subscribe_list
		{
			name:        "subscribe_list",
			aliases:     []string{"subscribe.list"},
			description: "查询订阅列表，支持按状态/类型/关键词筛选与 compact 精简投影",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"state":   map[string]any{"type": "string", "enum": []string{"R", "P", "S", "N", "H"}, "description": "状态过滤：R 订阅中 / P 暂停 / S 完成 / N 新建 / H 待定"},
					"type":    map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "媒体类型过滤"},
					"keyword": map[string]any{"type": "string", "description": "按片名关键词过滤"},
					"compact": map[string]any{"type": "boolean", "default": false, "description": "为 true 时仅返回高信噪比摘要字段，节省上下文"},
					"limit":   map[string]any{"type": "integer", "minimum": 1, "maximum": 200, "description": "返回最大条数"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询订阅列表", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     false,
			requiredScope: ScopeRead,
			handler:       s.toolSubscribeList,
		},
		// 6. subscribe_add
		{
			name:        "subscribe_add",
			aliases:     []string{"subscribe.add"},
			description: "添加订阅。可先用 media_search 获取 tmdbid 等身份信息；支持综艺衍生开关 include_variants 与白名单 include_variant_types",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":                 map[string]any{"type": "string", "description": "媒体标题"},
					"name":                  map[string]any{"type": "string", "description": "媒体标题（兼容别名，与 title 二选一）"},
					"year":                  map[string]any{"type": "string", "description": "年份"},
					"type":                  map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "媒体类型：电影/电视剧"},
					"season":                map[string]any{"type": "integer", "description": "季号（电视剧）"},
					"tmdbid":                map[string]any{"type": "integer", "description": "TMDB ID"},
					"doubanid":              map[string]any{"type": "string", "description": "豆瓣 ID"},
					"bangumiid":             map[string]any{"type": "integer", "description": "Bangumi ID"},
					"imdbid":                map[string]any{"type": "string", "description": "IMDB ID"},
					"media_source":          map[string]any{"type": "string", "description": "媒体来源，如 themoviedb/douban/bangumi/anilist"},
					"media_id":              map[string]any{"type": "string", "description": "来源对应的媒体 ID"},
					"include_variants":      map[string]any{"type": "boolean", "description": "剧集/综艺是否开启包含衍生内容（加更/纯享/特辑等，不扣正片进度）"},
					"include_variant_types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "衍生类型白名单（如 ['Plus','Special','Pilot']）"},
					"best_version":          map[string]any{"type": "boolean", "description": "是否开启洗版"},
					"best_version_full":     map[string]any{"type": "boolean", "description": "是否开启全集洗版"},
					"search_imdbid":         map[string]any{"type": "boolean", "description": "是否使用 IMDB ID 搜索"},
					"quality":               map[string]any{"type": "string", "description": "质量正则"},
					"resolution":            map[string]any{"type": "string", "description": "分辨率正则"},
					"effect":                map[string]any{"type": "string", "description": "特效正则"},
					"include":               map[string]any{"type": "string", "description": "包含关键词正则"},
					"exclude":               map[string]any{"type": "string", "description": "排除关键词正则"},
					"filter_groups":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "优先级规则组名称列表"},
					"sites":                 map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "限定站点 ID 列表"},
					"start_episode":         map[string]any{"type": "integer", "description": "起始集数"},
					"total_episode":         map[string]any{"type": "integer", "description": "总集数"},
					"episode_group":         map[string]any{"type": "string", "description": "TMDB 剧集组 ID"},
					"media_category":        map[string]any{"type": "string", "description": "二级媒体分类"},
					"save_path":             map[string]any{"type": "string", "description": "自定义保存目录"},
					"downloader":            map[string]any{"type": "string", "description": "指定下载器名称"},
					"custom_words":          map[string]any{"type": "string", "description": "订阅专属自定义识别词"},
					"keyword":               map[string]any{"type": "string", "description": "自定义搜索关键词"},
					"skip_notify":           map[string]any{"type": "boolean", "description": "是否跳过核心新增订阅通知（默认 false）"},
				},
				"required": []string{"title"},
			},
			annotations:   ToolAnnotations{Title: "添加订阅", ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true},
			adminOnly:     false,
			requiredScope: ScopeSubscribe,
			handler:       s.toolSubscribeAdd,
		},
		// 7. subscribe_update
		{
			name:        "subscribe_update",
			aliases:     []string{"subscribe.update"},
			description: "按订阅 ID 修改订阅配置（暂停/恢复、衍生开关与白名单、洗版、清晰度、包含/排除正则、规则组等）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":                    map[string]any{"type": "integer", "description": "订阅 ID，可通过 subscribe_list 获取"},
					"state":                 map[string]any{"type": "string", "enum": []string{"R", "P", "S", "N", "H"}, "description": "订阅状态：R 运行 / P 暂停 / S 完成 / N 新建 / H 待定"},
					"include_variants":      map[string]any{"type": "boolean", "description": "是否包含衍生内容"},
					"include_variant_types": map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "衍生类型白名单"},
					"best_version":          map[string]any{"type": "boolean", "description": "是否开启洗版"},
					"best_version_full":     map[string]any{"type": "boolean", "description": "是否开启全集洗版"},
					"search_imdbid":         map[string]any{"type": "boolean", "description": "是否使用 IMDB ID 搜索"},
					"quality":               map[string]any{"type": "string", "description": "质量过滤正则"},
					"resolution":            map[string]any{"type": "string", "description": "分辨率过滤正则"},
					"effect":                map[string]any{"type": "string", "description": "特效过滤正则"},
					"include":               map[string]any{"type": "string", "description": "包含正则"},
					"exclude":               map[string]any{"type": "string", "description": "排除正则"},
					"filter_groups":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "优先级规则组名称列表"},
					"sites":                 map[string]any{"type": "array", "items": map[string]any{"type": "integer"}, "description": "限定站点 ID 列表"},
					"start_episode":         map[string]any{"type": "integer", "description": "起始集数"},
					"total_episode":         map[string]any{"type": "integer", "description": "总集数"},
					"save_path":             map[string]any{"type": "string", "description": "保存目录"},
					"downloader":            map[string]any{"type": "string", "description": "指定下载器"},
					"custom_words":          map[string]any{"type": "string", "description": "自定义识别词"},
					"keyword":               map[string]any{"type": "string", "description": "自定义搜索关键词"},
					"episode_group":         map[string]any{"type": "string", "description": "剧集组 ID"},
					"media_category":        map[string]any{"type": "string", "description": "指定二级分类"},
				},
				"required": []string{"id"},
			},
			annotations:   ToolAnnotations{Title: "更新订阅配置", ReadOnlyHint: false, DestructiveHint: false, IdempotentHint: true},
			adminOnly:     false,
			requiredScope: ScopeSubscribe,
			handler:       s.toolSubscribeUpdate,
		},
		// 8. subscribe_search
		{
			name:        "subscribe_search",
			aliases:     []string{"subscribe.search"},
			description: "立即在后台触发指定订阅或全部运行中订阅执行站点搜索补全",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":           map[string]any{"type": "integer", "description": "指定订阅 ID，省略时搜索全部运行中订阅"},
					"force_search": map[string]any{"type": "boolean", "default": false, "description": "是否忽略缓存强制重新搜索"},
				},
			},
			annotations:   ToolAnnotations{Title: "触发订阅搜索", ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
			adminOnly:     false,
			requiredScope: ScopeSubscribe,
			handler:       s.toolSubscribeSearch,
		},
		// 9. subscribe_delete
		{
			name:        "subscribe_delete",
			aliases:     []string{"subscribe.delete"},
			description: "按订阅 ID 删除订阅（不可逆）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id": map[string]any{"type": "integer", "description": "订阅 ID，可通过 subscribe_list 获取"},
				},
				"required": []string{"id"},
			},
			annotations:   ToolAnnotations{Title: "删除订阅", ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: true},
			adminOnly:     false,
			requiredScope: ScopeSubscribe,
			handler:       s.toolSubscribeDelete,
		},
		// 10. download_list
		{
			name:        "download_list",
			aliases:     []string{"download.list"},
			description: "查询正在下载的任务列表",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "指定下载器名称，省略时查询默认下载器"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询下载中任务", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolDownloadList,
		},
		// 11. download_control
		{
			name:        "download_control",
			aliases:     []string{"download.control"},
			description: "控制下载任务：开始（start）、停止（stop）或删除（delete）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"hash":   map[string]any{"type": "string", "description": "下载任务 hash，可通过 download_list 获取"},
					"action": map[string]any{"type": "string", "enum": []string{"start", "stop", "delete"}, "description": "操作类型"},
					"name":   map[string]any{"type": "string", "description": "指定下载器名称，省略时操作默认下载器"},
				},
				"required": []string{"hash", "action"},
			},
			annotations:   ToolAnnotations{Title: "控制下载任务", ReadOnlyHint: false, DestructiveHint: true},
			adminOnly:     true,
			requiredScope: ScopeDownload,
			handler:       s.toolDownloadControl,
		},
		// 12. download_add
		{
			name:        "download_add",
			aliases:     []string{"download.add"},
			description: "手动添加种子或磁力链接到 BT/PT 下载器，自动按站点认证与代理预拉 .torrent、分配下载目录并记录下载历史（115 离线请使用 cloud_offline_submit）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"enclosure":          map[string]any{"type": "string", "description": "磁力链接或 .torrent HTTP(S) URL"},
					"torrent_content":    map[string]any{"type": "string", "description": "Base64 编码的 .torrent 文件内容"},
					"site":               map[string]any{"type": "integer", "description": "可选来源站点 ID（兼容 site_id）"},
					"site_name":          map[string]any{"type": "string", "description": "可选来源站点名称"},
					"page_url":           map[string]any{"type": "string", "description": "可选种子详情页 URL"},
					"title":              map[string]any{"type": "string", "description": "自定义识别标题，省略时自动提取"},
					"description":        map[string]any{"type": "string", "description": "种子副标题"},
					"downloader":         map[string]any{"type": "string", "description": "指定下载器名称，省略时按站点绑定与系统默认解析"},
					"save_path":          map[string]any{"type": "string", "description": "保存目录，省略时按识别结果自动分配"},
					"tmdbid":             map[string]any{"type": "integer", "description": "TMDB ID"},
					"media_source":       map[string]any{"type": "string", "enum": []string{"themoviedb", "douban", "bangumi", "anilist"}, "description": "媒体识别来源"},
					"media_id":           map[string]any{"type": "string", "description": "来源对应的媒体 ID"},
					"allow_unrecognized": map[string]any{"type": "boolean", "default": false, "description": "无法识别媒体时是否仍按种子标题下载"},
				},
			},
			annotations:   ToolAnnotations{Title: "添加下载任务", ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
			adminOnly:     true,
			requiredScope: ScopeDownload,
			handler:       s.toolDownloadAdd,
		},
		// 13. download_history
		{
			name:        "download_history",
			aliases:     []string{"download.history"},
			description: "分页查询近期下载历史记录",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"page":  map[string]any{"type": "integer", "default": 1, "minimum": 1, "description": "页码（从 1 开始）"},
					"count": map[string]any{"type": "integer", "default": 20, "minimum": 1, "maximum": 100, "description": "每页条数（1-100）"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询下载历史", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolDownloadHistory,
		},
		// 14. transfer_preview
		{
			name:        "transfer_preview",
			aliases:     []string{"transfer.preview"},
			description: "按当前重命名格式与分类配置预览整理后的目录、文件名、完整路径与 content_variant（不移动文件）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":        map[string]any{"type": "string", "description": "种子名、文件名或完整文件路径"},
					"subtitle":     map[string]any{"type": "string", "description": "可选副标题"},
					"custom_words": map[string]any{"type": "string", "description": "可选临时识别词（多行）"},
					"media_source": map[string]any{"type": "string", "description": "可选媒体数据源"},
					"media_id":     map[string]any{"type": "string", "description": "可选已识别的原生媒体 ID"},
					"type":         map[string]any{"type": "string", "enum": []string{"电影", "电视剧"}, "description": "可选媒体类型"},
				},
				"required": []string{"title"},
			},
			annotations:   ToolAnnotations{Title: "预览重命名与整理路径", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolTransferPreview,
		},
		// 15. transfer_history
		{
			name:        "transfer_history",
			aliases:     []string{"transfer.history"},
			description: "分页查询文件整理历史记录，支持按片名关键词与成功/失败状态（status=false 排查失败原因）过滤",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"title":  map[string]any{"type": "string", "description": "可选片名/路径关键词"},
					"status": map[string]any{"type": "boolean", "description": "可选状态过滤：true 成功 / false 失败"},
					"page":   map[string]any{"type": "integer", "default": 1, "minimum": 1, "description": "页码"},
					"count":  map[string]any{"type": "integer", "default": 20, "minimum": 1, "maximum": 100, "description": "每页条数（1-100）"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询整理历史", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolTransferHistory,
		},
		// 16. transfer_queue
		{
			name:          "transfer_queue",
			aliases:       []string{"transfer.queue"},
			description:   "查询当前正在等待或执行中的文件整理队列",
			inputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			annotations:   ToolAnnotations{Title: "查询整理队列", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolTransferQueue,
		},
		// 17. transfer_run
		{
			name:          "transfer_run",
			aliases:       []string{"transfer.run"},
			description:   "立即在后台触发一次下载器已完成任务的扫描与整理",
			inputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			annotations:   ToolAnnotations{Title: "触发立即整理", ReadOnlyHint: false, DestructiveHint: false},
			adminOnly:     true,
			requiredScope: ScopeAdmin,
			handler:       s.toolTransferRun,
		},
		// 18. site_list
		{
			name:        "site_list",
			aliases:     []string{"site.list"},
			description: "列出站点名称、域名、启用状态、优先级与流控配置（已脱敏，不含 Cookie/Token）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"active_only": map[string]any{"type": "boolean", "default": false, "description": "为 true 时仅返回已启用站点"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询站点列表", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolSiteList,
		},
		// 19. workflow_list
		{
			name:          "workflow_list",
			aliases:       []string{"workflow.list"},
			description:   "查询全部工作流及其触发器、状态与最近执行结果",
			inputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			annotations:   ToolAnnotations{Title: "查询工作流列表", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolWorkflowList,
		},
		// 20. workflow_run
		{
			name:        "workflow_run",
			aliases:     []string{"workflow.run"},
			description: "按工作流 ID 执行指定工作流",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"id":         map[string]any{"type": "integer", "description": "工作流 ID，可通过 workflow_list 获取"},
					"from_begin": map[string]any{"type": "boolean", "default": true, "description": "是否从头开始执行"},
				},
				"required": []string{"id"},
			},
			annotations:   ToolAnnotations{Title: "执行工作流", ReadOnlyHint: false, DestructiveHint: false},
			adminOnly:     true,
			requiredScope: ScopeAdmin,
			handler:       s.toolWorkflowRun,
		},
		// 21. system_status
		{
			name:          "system_status",
			aliases:       []string{"system.status"},
			description:   "查询系统运行状态摘要：版本、订阅数、下载中任务数、启用站点数、整理队列与重命名变体状态",
			inputSchema:   map[string]any{"type": "object", "properties": map[string]any{}},
			annotations:   ToolAnnotations{Title: "查询系统状态", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolSystemStatus,
		},
		// 22. system_logs
		{
			name:        "system_logs",
			aliases:     []string{"system.logs"},
			description: "按板块（all/subscribe/transfer/download/cloud115/mediaproxy/search/mediaserver/workflow/plugin/system）、级别与关键词查询结构化日志",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"scope":        map[string]any{"type": "string", "default": "all", "description": "日志板块名称，默认 all"},
					"level":        map[string]any{"type": "string", "enum": []string{"DEBUG", "INFO", "WARNING", "ERROR"}, "description": "最低日志级别"},
					"q":            map[string]any{"type": "string", "description": "关键词过滤"},
					"subscribe_id": map[string]any{"type": "integer", "description": "按订阅 ID 过滤链路日志"},
					"workflow_id":  map[string]any{"type": "integer", "description": "按工作流 ID 过滤链路日志"},
					"limit":        map[string]any{"type": "integer", "default": 50, "minimum": 1, "maximum": 200, "description": "返回最大条数（1-200）"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询系统日志", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolSystemLogs,
		},
		// 23. cloud_offline_submit
		{
			name:        "cloud_offline_submit",
			description: "向 115 云盘提交 magnet/ed2k 离线下载任务（支持批量最多 20 条、指定离线目录 wp_path_id/save_path 与整理目标 target_cid）。私有 PT HTTP .torrent 请改用 download_add",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url":        map[string]any{"type": "string", "description": "单条 magnet: 或 ed2k:// 离线链接"},
					"urls":       map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "maxItems": 20, "description": "批量 magnet:/ed2k:// 离线链接（单次最多 20 条）"},
					"wp_path_id": map[string]any{"type": "string", "description": "可选 115 离线下载落地目录 CID（可通过 cloud_files_list 获取）"},
					"save_path":  map[string]any{"type": "string", "description": "可选 115 离线下载落地目录路径（未传 wp_path_id 时自动解析为 CID）"},
					"target_cid": map[string]any{"type": "string", "description": "可选离线完成后目标整理目录 CID"},
				},
			},
			annotations:   ToolAnnotations{Title: "提交 115 离线任务", ReadOnlyHint: false, DestructiveHint: false, OpenWorldHint: true},
			adminOnly:     true,
			requiredScope: ScopeDownload,
			handler:       s.toolCloudOfflineSubmit,
		},
		// 24. cloud_offline_tasks
		{
			name:        "cloud_offline_tasks",
			description: "查询 115 离线下载任务追踪列表，支持按状态过滤；refresh=true 时受 30 秒节流保护同步一次远端进度",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"status":  map[string]any{"type": "string", "enum": []string{"pending", "completed", "failed", "transferred"}, "description": "可选状态过滤"},
					"refresh": map[string]any{"type": "boolean", "default": false, "description": "是否触发远端同步（受至少 30 秒节流保护）"},
					"limit":   map[string]any{"type": "integer", "default": 20, "minimum": 1, "maximum": 100, "description": "返回最大条数（1-100）"},
				},
			},
			annotations:   ToolAnnotations{Title: "查询 115 离线任务", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolCloudOfflineTasks,
		},
		// 25. cloud_files_list
		{
			name:        "cloud_files_list",
			description: "只读浏览 115（u115）或移动云盘（u139）目录内容，返回脱敏 fileid、路径、类型与体积（严禁访问 local 本地文件系统）",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"storage": map[string]any{"type": "string", "enum": []string{"u115", "u139"}, "default": "u115", "description": "云盘类型：仅允许 u115 或 u139"},
					"path":    map[string]any{"type": "string", "default": "/", "description": "云盘目录路径（严禁包含 ..）"},
					"fileid":  map[string]any{"type": "string", "description": "可选云盘目录 CID/FileID"},
					"limit":   map[string]any{"type": "integer", "default": 50, "minimum": 1, "maximum": 200, "description": "返回最大条数（1-200）"},
				},
			},
			annotations:   ToolAnnotations{Title: "浏览云盘文件", ReadOnlyHint: true, IdempotentHint: true},
			adminOnly:     true,
			requiredScope: ScopeRead,
			handler:       s.toolCloudFilesList,
		},
		// 26. cloud_files_delete
		{
			name:        "cloud_files_delete",
			description: "受控移入回收站删除单个 115（u115）或移动云盘（u139）条目：强制两阶段确认（先 dry_run=true 获取 120s 一次性 confirm_token，再以 dry_run=false + 精确 fileid + confirm_token 执行），默认禁删目录且严禁删除根目录与配置媒体库/下载根",
			inputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"storage":       map[string]any{"type": "string", "enum": []string{"u115", "u139"}, "default": "u115", "description": "云盘类型：仅允许 u115 或 u139（严禁 local）"},
					"fileid":        map[string]any{"type": "string", "description": "目标云盘文件/目录 FileID（dry_run=false 时必填且须与令牌精确匹配）"},
					"path":          map[string]any{"type": "string", "description": "目标云盘路径（dry_run=true 时与 fileid 至少提供一个）"},
					"allow_dir":     map[string]any{"type": "boolean", "default": false, "description": "是否允许删除目录（默认 false 禁删目录）"},
					"dry_run":       map[string]any{"type": "boolean", "default": true, "description": "true 为第一阶段预览并签发一次性 confirm_token；false 为第二阶段执行移入回收站"},
					"confirm_token": map[string]any{"type": "string", "description": "第一阶段 dry_run=true 返回的 120s 一次性确认令牌（dry_run=false 时必填）"},
				},
			},
			annotations:   ToolAnnotations{Title: "受控删除云盘条目", ReadOnlyHint: false, DestructiveHint: true, IdempotentHint: false},
			adminOnly:     true,
			requiredScope: ScopeAdmin,
			handler:       s.toolCloudFilesDelete,
		},
	}

	s.tools = tools
	s.toolMap = make(map[string]*registeredTool, len(tools))
	s.toolAliasMap = make(map[string]*registeredTool, len(tools))
	for _, t := range tools {
		if !IsValidMCPToolName(t.name) {
			panic(fmt.Sprintf("mcp: 内建工具名 %q 违反 ^[a-zA-Z0-9_-]{1,64}$ 规范", t.name))
		}
		if _, dup := s.toolMap[t.name]; dup {
			panic(fmt.Sprintf("mcp: 重复注册内建工具名 %q", t.name))
		}
		s.toolMap[t.name] = t
		for _, alias := range t.aliases {
			alias = strings.TrimSpace(alias)
			if alias == "" || alias == t.name {
				continue
			}
			if _, dup := s.toolAliasMap[alias]; dup {
				panic(fmt.Sprintf("mcp: 重复注册内建工具别名 %q", alias))
			}
			s.toolAliasMap[alias] = t
		}
	}
}

var (
	validMCPToolNameRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	invalidMCPCharRe   = regexp.MustCompile(`[^a-zA-Z0-9_-]`)
)

// FormatPluginToolName 将插件 ID 与工具名格式化为合法的 MCP 工具名：plugin_<id>_<tool>（仅含 [a-zA-Z0-9_-]，≤ 64 字符）。
// 短名（≤64）保持 100% 向后兼容；超长名保留可读前缀并追加 8 位稳定 SHA-256 摘要后缀，杜绝截断碰撞。
func FormatPluginToolName(pluginID, toolName string) string {
	rawID := strings.TrimSpace(pluginID)
	rawTool := strings.TrimSpace(toolName)
	cleanID := invalidMCPCharRe.ReplaceAllString(rawID, "_")
	cleanTool := invalidMCPCharRe.ReplaceAllString(rawTool, "_")
	full := "plugin_" + cleanID + "_" + cleanTool
	if len(full) <= 64 {
		return full
	}
	return withStableToolHash(full, rawID, rawTool, 0)
}

func withStableToolHash(base, pluginID, toolName string, salt int) string {
	var payload string
	if salt == 0 {
		payload = pluginID + "\x00" + toolName
	} else {
		payload = fmt.Sprintf("%s\x00%s\x00%d", pluginID, toolName, salt)
	}
	sum := sha256.Sum256([]byte(payload))
	suffix := "_" + hex.EncodeToString(sum[:4]) // 9 字节："_" + 8 位 hex
	maxPrefix := 64 - len(suffix)
	prefix := base
	if len(prefix) > maxPrefix {
		prefix = prefix[:maxPrefix]
	}
	return prefix + suffix
}

// IsValidMCPToolName 校验工具名是否符合 MCP 客户端通用命名规则（[a-zA-Z0-9_-]，1~64 字符）。
func IsValidMCPToolName(name string) bool {
	return validMCPToolNameRe.MatchString(name)
}

func (s *Server) dynamicPluginTools() []*registeredTool {
	if s.backend == nil || s.backend.Plugins == nil {
		return nil
	}
	specs := s.backend.Plugins.ListTools()
	if len(specs) == 0 {
		return nil
	}
	seenNames := make(map[string]struct{}, len(specs))
	seenSpecs := make(map[string]struct{}, len(specs))
	isNameTaken := func(name string) bool {
		if _, isBuiltin := s.toolMap[name]; isBuiltin {
			return true
		}
		if _, isAlias := s.toolAliasMap[name]; isAlias {
			return true
		}
		_, dup := seenNames[name]
		return dup
	}
	out := make([]*registeredTool, 0, len(specs))
	for _, raw := range specs {
		spec := raw
		specKey := strings.TrimSpace(spec.PluginID) + "\x00" + strings.TrimSpace(spec.ToolName)
		if specKey != "\x00" {
			if _, dupSpec := seenSpecs[specKey]; dupSpec {
				continue
			}
			seenSpecs[specKey] = struct{}{}
		}
		fullName := strings.TrimSpace(spec.FullName)
		if fullName == "" || !IsValidMCPToolName(fullName) {
			fullName = FormatPluginToolName(spec.PluginID, spec.ToolName)
		}
		if !IsValidMCPToolName(fullName) {
			continue
		}
		if isNameTaken(fullName) {
			// 不同插件工具发生名称碰撞时派生稳定短哈希消歧名，严禁静默丢弃
			base := fullName
			resolved := ""
			for salt := 0; salt < 16; salt++ {
				cand := withStableToolHash(base, strings.TrimSpace(spec.PluginID), strings.TrimSpace(spec.ToolName), salt)
				if IsValidMCPToolName(cand) && !isNameTaken(cand) {
					resolved = cand
					break
				}
			}
			if resolved == "" {
				continue
			}
			fullName = resolved
		}
		seenNames[fullName] = struct{}{}

		schema := spec.InputSchema
		if schema == nil {
			schema = map[string]any{
				"type":       "object",
				"properties": map[string]any{},
			}
		}
		desc := strings.TrimSpace(spec.Description)
		if desc == "" {
			desc = fmt.Sprintf("插件 %s 提供的工具 %s", spec.PluginID, spec.ToolName)
		}
		// 安全铁律：插件工具默认 adminOnly，仅当显式声明 read_only 且获用户授权后才对普通 MCP 用户开放
		adminOnly := !(spec.ReadOnly && spec.AllowedForUser)
		reqScope := ScopeAdmin
		if spec.ReadOnly {
			reqScope = ScopeRead
		}
		pluginID := spec.PluginID
		toolName := spec.ToolName
		out = append(out, &registeredTool{
			name:        fullName,
			description: desc,
			inputSchema: schema,
			annotations: ToolAnnotations{
				Title:           fmt.Sprintf("%s / %s", pluginID, toolName),
				ReadOnlyHint:    spec.ReadOnly,
				DestructiveHint: !spec.ReadOnly,
			},
			adminOnly:     adminOnly,
			requiredScope: reqScope,
			handler: func(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
				if s.backend == nil || s.backend.Plugins == nil {
					return "", errors.New("插件后端未装配")
				}
				res, err := s.backend.Plugins.InvokeTool(ctx, pluginID, toolName, args, principal)
				if err != nil {
					return "", err
				}
				switch v := res.(type) {
				case string:
					return v, nil
				case []byte:
					return string(v), nil
				default:
					return mustJSON(v), nil
				}
			},
		})
	}
	return out
}

func (s *Server) resolveTool(name string) *registeredTool {
	if t, ok := s.toolMap[name]; ok {
		return t
	}
	if t, ok := s.toolAliasMap[name]; ok {
		return t
	}
	for _, dt := range s.dynamicPluginTools() {
		if dt.name == name {
			return dt
		}
	}
	return nil
}

// ==================== 22 个工具处理器实现 ====================

func (s *Server) toolMediaSearch(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	title, err := requireNonEmptyString(args, "title")
	if err != nil {
		return "", err
	}
	sourceRaw, err := optionalString(args, "source")
	if err != nil {
		return "", err
	}
	source, err := normalizeMCPMetadataSource(sourceRaw)
	if err != nil {
		return "", err
	}
	mtype, err := optionalSearchMediaType(args)
	if err != nil {
		return "", err
	}
	if s.backend.Media == nil {
		return "", errors.New("媒体搜索后端未装配")
	}
	var (
		meta   *domain.ParsedMedia
		medias []domain.MediaInfo
	)
	if typed, ok := s.backend.Media.(MediaSearchWithTypeBackend); ok {
		meta, medias, err = typed.SearchWithType(ctx, title, source, mtype)
	} else {
		meta, medias, err = s.backend.Media.Search(ctx, title, source)
	}
	if err != nil {
		return "", err
	}
	limit := min(len(medias), 10)
	items := make([]map[string]any, 0, limit)
	for _, m := range medias[:limit] {
		items = append(items, serializeMediaSummary(&m))
	}
	return mustJSON(map[string]any{
		"meta":    serializeMetaSummary(meta),
		"results": items,
	}), nil
}

func (s *Server) toolMediaRecognize(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	title, err := requireNonEmptyString(args, "title")
	if err != nil {
		return "", err
	}
	subtitle, err := optionalString(args, "subtitle")
	if err != nil {
		return "", err
	}
	sourceRaw, err := optionalString(args, "source")
	if err != nil {
		return "", err
	}
	source, err := normalizeMCPMetadataSource(sourceRaw)
	if err != nil {
		return "", err
	}
	if s.backend.Media == nil {
		return "", errors.New("媒体识别后端未装配")
	}
	meta, media, err := s.backend.Media.Recognize(ctx, title, subtitle, source)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{
		"recognized": media != nil,
		"meta":       serializeMetaSummary(meta),
		"media":      serializeMediaSummary(media),
	}), nil
}

func (s *Server) toolMediaExists(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	title, err := optionalString(args, "title")
	if err != nil {
		return "", err
	}
	tmdbID, hasTMDB, err := optionalPositiveInt(args, "tmdbid")
	if err != nil {
		return "", err
	}
	if title == "" && !hasTMDB {
		return "", invalidArg("title 与 tmdbid 至少提供一个")
	}
	mtype, err := optionalMediaType(args, "type")
	if err != nil {
		return "", err
	}
	season, err := optionalNonNegIntPtr(args, "season")
	if err != nil {
		return "", err
	}
	server, err := optionalString(args, "server")
	if err != nil {
		return "", err
	}
	if s.backend.Media == nil {
		return "", errors.New("媒体库存后端未装配")
	}
	res, err := s.backend.Media.Exists(ctx, title, tmdbID, mtype, season, server)
	if err != nil {
		return "", err
	}
	if res == nil || !res.Recognized {
		return mustJSON(map[string]any{"exists": false, "recognized": false, "message": "未识别到目标媒体"}), nil
	}
	seasonsOut := map[string][]int{}
	for k, eps := range res.Seasons {
		if season != nil && k != *season {
			continue
		}
		seasonsOut[strconv.Itoa(k)] = eps
	}
	return mustJSON(map[string]any{
		"exists":      res.Exists,
		"recognized":  true,
		"server":      res.Server,
		"server_type": res.ServerType,
		"item_id":     res.ItemID,
		"media":       serializeMediaSummary(res.Media),
		"seasons":     seasonsOut,
	}), nil
}

func (s *Server) toolTorrentSearch(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	title, err := optionalString(args, "title")
	if err != nil {
		return "", err
	}
	tmdbID, _, err := optionalPositiveInt(args, "tmdbid")
	if err != nil {
		return "", err
	}
	doubanID, err := optionalString(args, "doubanid")
	if err != nil {
		return "", err
	}
	bangumiID, _, err := optionalPositiveInt(args, "bangumiid")
	if err != nil {
		return "", err
	}
	if title == "" && tmdbID == 0 && doubanID == "" && bangumiID == 0 {
		return "", invalidArg("title、tmdbid、doubanid、bangumiid 至少提供一个")
	}
	mtype, err := optionalMediaType(args, "type")
	if err != nil {
		return "", err
	}
	season, err := optionalNonNegIntPtr(args, "season")
	if err != nil {
		return "", err
	}
	sites, err := optionalPositiveInt64Slice(args, "sites")
	if err != nil {
		return "", err
	}
	ruleGroups, err := optionalStringSlice(args, "rule_groups")
	if err != nil {
		return "", err
	}
	limit, err := clampIntArg(args, "limit", 20, 1, 50)
	if err != nil {
		return "", err
	}
	if s.backend.Torrent == nil {
		return "", errors.New("站源种子搜索后端未装配")
	}
	rows, err := s.backend.Torrent.Search(ctx, TorrentSearchRequest{
		Title:      title,
		TMDBID:     tmdbID,
		DoubanID:   doubanID,
		BangumiID:  bangumiID,
		Type:       mtype,
		Season:     season,
		Sites:      sites,
		RuleGroups: ruleGroups,
	})
	if err != nil {
		return "", err
	}
	retN := min(len(rows), limit)
	items := make([]map[string]any, 0, retN)
	for _, row := range rows[:retN] {
		item := map[string]any{
			"site":          row.Torrent.SiteID,
			"site_name":     row.Torrent.SiteName,
			"title":         row.Torrent.Title,
			"description":   truncateRunes(row.Torrent.Description, 200),
			"size":          row.Torrent.Size,
			"seeders":       row.Torrent.Seeders,
			"peers":         row.Torrent.Peers,
			"volume_factor": row.Torrent.Freeleech,
			"pubdate":       row.Torrent.PubDate,
			"enclosure":     row.Torrent.Enclosure,
			"page_url":      row.Torrent.PageURL,
		}
		if row.Meta != nil {
			item["content_variant"] = string(row.Meta.ContentVariant)
			item["resolution"] = row.Meta.ResourcePix
			item["video_codec"] = row.Meta.VideoEncode
			item["release_group"] = row.Meta.ResourceTeam
		}
		items = append(items, item)
	}
	return mustJSON(map[string]any{
		"total":    len(rows),
		"returned": len(items),
		"items":    items,
	}), nil
}

func (s *Server) toolSubscribeList(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	state, err := optionalString(args, "state")
	if err != nil {
		return "", err
	}
	if state != "" && state != "R" && state != "P" && state != "S" && state != "N" && state != "H" {
		return "", invalidArg("state 仅支持 R/P/S/N/H")
	}
	keyword, err := optionalString(args, "keyword")
	if err != nil {
		return "", err
	}
	mtype, err := optionalMediaType(args, "type")
	if err != nil {
		return "", err
	}
	compact, err := optionalBool(args, "compact", false)
	if err != nil {
		return "", err
	}
	var limit int
	hasLimit := false
	if _, ok := args["limit"]; ok && args["limit"] != nil {
		limit, err = clampIntArg(args, "limit", 50, 1, 200)
		if err != nil {
			return "", err
		}
		hasLimit = true
	}
	if s.backend.Subscribe == nil {
		return "", errors.New("订阅后端未装配")
	}
	subs, err := s.backend.Subscribe.List(ctx, state)
	if err != nil {
		return "", err
	}
	kwLow := strings.ToLower(strings.TrimSpace(keyword))
	out := make([]any, 0, len(subs))
	for _, sub := range subs {
		// 非管理员个人令牌严格隔离：仅返回本人归属订阅
		if !principal.IsAdmin && sub.Username != principal.Username {
			continue
		}
		if mtype != "" && sub.Type != string(mtype) {
			continue
		}
		if kwLow != "" && !strings.Contains(strings.ToLower(sub.Name), kwLow) {
			continue
		}
		if compact {
			out = append(out, serializeSubscribeCompact(sub))
		} else {
			out = append(out, sub)
		}
		if hasLimit && len(out) >= limit {
			break
		}
	}
	return mustJSON(out), nil
}

func (s *Server) toolSubscribeAdd(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	title, err := optionalString(args, "title")
	if err != nil {
		return "", err
	}
	if title == "" {
		title, err = optionalString(args, "name")
		if err != nil {
			return "", err
		}
	}
	if title == "" {
		return "", invalidArg("缺少必填参数 title")
	}
	if _, err := optionalMediaType(args, "type"); err != nil {
		return "", err
	}
	if _, err := optionalNonNegIntPtr(args, "season"); err != nil {
		return "", err
	}
	if _, err := optionalNonNegIntPtr(args, "tmdbid"); err != nil {
		return "", err
	}
	if _, err := optionalNonNegIntPtr(args, "bangumiid"); err != nil {
		return "", err
	}
	if _, err := optionalNonNegIntPtr(args, "start_episode"); err != nil {
		return "", err
	}
	if _, err := optionalNonNegIntPtr(args, "total_episode"); err != nil {
		return "", err
	}
	if s.backend.Subscribe == nil {
		return "", errors.New("订阅后端未装配")
	}
	callArgs := make(map[string]any, len(args)+1)
	for k, v := range args {
		callArgs[k] = v
	}
	callArgs["title"] = title
	id, msg, err := s.backend.Subscribe.Add(ContextWithPrincipal(ctx, principal), principal.Username, callArgs)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{
		"success": id > 0,
		"id":      id,
		"message": msg,
	}), nil
}

func (s *Server) toolSubscribeUpdate(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	sid, ok, err := optionalPositiveInt(args, "id")
	if err != nil || !ok {
		return "", invalidArg("缺少必填参数 id（正整数）")
	}
	if s.backend.Subscribe == nil {
		return "", errors.New("订阅后端未装配")
	}
	existing, err := s.backend.Subscribe.Get(ctx, int64(sid))
	if err != nil {
		return "", err
	}
	if existing == nil {
		return "", invalidArg("订阅不存在：%d", sid)
	}
	if !principal.IsAdmin && (existing.Username == "" || existing.Username != principal.Username) {
		return "", permissionDenied("无权访问或修改其他用户的订阅")
	}

	safePatch := make(map[string]any)
	for k, v := range args {
		if k == "id" {
			continue
		}
		// 严格字段白名单拦截
		if _, allowed := SubscribeUpdatableFields[k]; !allowed {
			return "", invalidArg("不支持通过 subscribe_update 修改字段：%s", k)
		}
		if k == "state" {
			st, isStr := v.(string)
			st = strings.ToUpper(strings.TrimSpace(st))
			if !isStr || (st != "R" && st != "P" && st != "S" && st != "N" && st != "H") {
				return "", invalidArg("state 仅支持 R/P/S/N/H")
			}
			v = st
		}
		if k == "include_variants" || k == "best_version" || k == "best_version_full" || k == "search_imdbid" {
			if bv, isBool := v.(bool); isBool {
				if bv {
					v = 1
				} else {
					v = 0
				}
			}
		}
		safePatch[k] = v
	}
	if len(safePatch) == 0 {
		return "", invalidArg("未提供任何需要更新的字段")
	}

	updated, err := s.backend.Subscribe.Update(ctx, int64(sid), safePatch)
	if err != nil {
		return "", err
	}
	if s.backend.Events != nil {
		s.backend.Events.Publish(ctx, domain.EventSubscribeModified, map[string]any{
			"subscribe_id":   sid,
			"subscribe_info": updated,
		})
	}
	updatedFields := make([]string, 0, len(safePatch))
	for k := range safePatch {
		updatedFields = append(updatedFields, k)
	}
	sort.Strings(updatedFields)

	var subView any
	if updated != nil {
		subView = updated
	}
	return mustJSON(map[string]any{
		"success":        true,
		"id":             sid,
		"updated_fields": updatedFields,
		"subscribe":      subView,
	}), nil
}

func (s *Server) toolSubscribeSearch(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	sid, hasID, err := optionalPositiveInt(args, "id")
	if err != nil {
		return "", err
	}
	forceSearch, err := optionalBool(args, "force_search", false)
	if err != nil {
		return "", err
	}
	if s.backend.Subscribe == nil {
		return "", errors.New("订阅后端未装配")
	}
	if hasID {
		sub, err := s.backend.Subscribe.Get(ctx, int64(sid))
		if err != nil {
			return "", err
		}
		if sub == nil {
			return "", invalidArg("订阅不存在：%d", sid)
		}
		if !principal.IsAdmin && (sub.Username == "" || sub.Username != principal.Username) {
			return "", permissionDenied("无权访问或触发其他用户的订阅搜索")
		}
		id64 := int64(sid)
		if err := s.backend.Subscribe.TriggerSearch(ctx, &id64, forceSearch); err != nil {
			return "", err
		}
		return mustJSON(map[string]any{
			"success":      true,
			"triggered":    true,
			"id":           sid,
			"name":         sub.Name,
			"force_search": forceSearch,
			"message":      fmt.Sprintf("已在后台触发订阅「%s」搜索", sub.Name),
		}), nil
	}

	// 全量搜索仅限管理员
	if !principal.IsAdmin {
		return "", permissionDenied("仅管理员可触发全量订阅搜索，请指定本人订阅 id")
	}
	if err := s.backend.Subscribe.TriggerSearch(ctx, nil, forceSearch); err != nil {
		return "", err
	}
	return mustJSON(map[string]any{
		"success":      true,
		"triggered":    true,
		"scope":        "all",
		"force_search": forceSearch,
		"message":      "已在后台触发全部运行中订阅搜索",
	}), nil
}

func (s *Server) toolSubscribeDelete(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	sid, ok, err := optionalPositiveInt(args, "id")
	if err != nil || !ok {
		return "", invalidArg("缺少必填参数 id（正整数）")
	}
	if s.backend.Subscribe == nil {
		return "", errors.New("订阅后端未装配")
	}
	sub, err := s.backend.Subscribe.Get(ctx, int64(sid))
	if err != nil {
		return "", err
	}
	if sub == nil {
		return "", invalidArg("订阅不存在：%d", sid)
	}
	if !principal.IsAdmin && (sub.Username == "" || sub.Username != principal.Username) {
		return "", permissionDenied("无权删除其他用户的订阅")
	}
	if err := s.backend.Subscribe.Delete(ctx, int64(sid)); err != nil {
		return "", err
	}
	if s.backend.Events != nil {
		s.backend.Events.Publish(ctx, domain.EventSubscribeDeleted, map[string]any{
			"subscribe_id":   sid,
			"subscribe_info": sub,
		})
	}
	return mustJSON(map[string]any{"success": true, "id": sid}), nil
}

func (s *Server) toolDownloadList(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	name, err := optionalString(args, "name")
	if err != nil {
		return "", err
	}
	if s.backend.Download == nil {
		return "", errors.New("下载后端未装配")
	}
	items, err := s.backend.Download.List(ctx, name)
	if err != nil {
		return "", err
	}
	if items == nil {
		items = []DownloadItem{}
	}
	return mustJSON(items), nil
}

func (s *Server) toolDownloadControl(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	hash, err := requireNonEmptyString(args, "hash")
	if err != nil {
		return "", err
	}
	if strings.EqualFold(hash, "all") || strings.Contains(hash, "|") {
		return "", invalidArg("非法的下载任务 hash")
	}
	action, err := requireNonEmptyString(args, "action")
	if err != nil {
		return "", err
	}
	if action != "start" && action != "stop" && action != "delete" {
		return "", invalidArg("action 仅支持 start/stop/delete")
	}
	name, err := optionalString(args, "name")
	if err != nil {
		return "", err
	}
	if s.backend.Download == nil {
		return "", errors.New("下载后端未装配")
	}
	ok, err := s.backend.Download.Control(ctx, hash, action, name)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{"success": ok, "hash": hash, "action": action}), nil
}

func (s *Server) toolDownloadAdd(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	enclosure, err := optionalString(args, "enclosure")
	if err != nil {
		return "", err
	}
	torrentContent, err := optionalString(args, "torrent_content")
	if err != nil {
		return "", err
	}
	if enclosure == "" && torrentContent == "" {
		return "", invalidArg("enclosure 与 torrent_content 至少提供一个")
	}
	if _, _, err := optionalPositiveInt(args, "tmdbid"); err != nil {
		return "", err
	}
	if _, _, err := optionalPositiveInt(args, "site"); err != nil {
		return "", err
	}
	if _, _, err := optionalPositiveInt(args, "site_id"); err != nil {
		return "", err
	}
	if _, err := optionalBool(args, "allow_unrecognized", false); err != nil {
		return "", err
	}
	if s.backend.Download == nil {
		return "", errors.New("下载后端未装配")
	}
	ok, msg, data, err := s.backend.Download.Add(ctx, principal.Username, args)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{"success": ok, "message": msg, "data": data}), nil
}

func (s *Server) toolDownloadHistory(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	page, err := clampIntArg(args, "page", 1, 1, 1000)
	if err != nil {
		return "", err
	}
	count, err := clampIntArg(args, "count", 20, 1, 100)
	if err != nil {
		return "", err
	}
	if s.backend.Download == nil {
		return "", errors.New("下载历史后端未装配")
	}
	items, err := s.backend.Download.History(ctx, page, count)
	if err != nil {
		return "", err
	}
	if items == nil {
		items = []DownloadHistoryItem{}
	}
	return mustJSON(map[string]any{"page": page, "count": len(items), "items": items}), nil
}

func (s *Server) toolTransferPreview(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	if _, err := requireNonEmptyString(args, "title"); err != nil {
		return "", err
	}
	if _, err := optionalMediaType(args, "type"); err != nil {
		return "", err
	}
	if s.backend.Transfer == nil {
		return "", errors.New("文件整理后端未装配")
	}
	ok, msg, data, err := s.backend.Transfer.Preview(ctx, args)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{"success": ok, "message": msg, "data": data}), nil
}

func (s *Server) toolTransferHistory(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	page, err := clampIntArg(args, "page", 1, 1, 1000)
	if err != nil {
		return "", err
	}
	count, err := clampIntArg(args, "count", 20, 1, 100)
	if err != nil {
		return "", err
	}
	title, err := optionalString(args, "title")
	if err != nil {
		return "", err
	}
	var statusPtr *bool
	if raw, ok := args["status"]; ok && raw != nil {
		b, isBool := raw.(bool)
		if !isBool {
			return "", invalidArg("status 必须为布尔值（true 成功 / false 失败）")
		}
		statusPtr = &b
	}
	if s.backend.Transfer == nil {
		return "", errors.New("整理历史后端未装配")
	}
	items, err := s.backend.Transfer.History(ctx, title, statusPtr, page, count)
	if err != nil {
		return "", err
	}
	if items == nil {
		items = []TransferHistoryItem{}
	}
	return mustJSON(map[string]any{"page": page, "count": len(items), "items": items}), nil
}

func (s *Server) toolTransferQueue(ctx context.Context, _ map[string]any, _ *Principal) (string, error) {
	if s.backend.Transfer == nil {
		return "", errors.New("整理队列后端未装配")
	}
	jobs, err := s.backend.Transfer.Queue(ctx)
	if err != nil {
		return "", err
	}
	items := make([]map[string]any, 0, len(jobs))
	for _, j := range jobs {
		tasks := j.Tasks
		if len(tasks) > 20 {
			tasks = tasks[:20]
		}
		items = append(items, map[string]any{
			"title":      j.Title,
			"season":     j.Season,
			"task_count": len(j.Tasks),
			"tasks":      tasks,
		})
	}
	return mustJSON(map[string]any{"job_count": len(items), "jobs": items}), nil
}

func (s *Server) toolTransferRun(ctx context.Context, _ map[string]any, _ *Principal) (string, error) {
	if s.backend.Transfer == nil {
		return "", errors.New("文件整理后端未装配")
	}
	if err := s.backend.Transfer.RunAsync(ctx); err != nil {
		return "", err
	}
	return mustJSON(map[string]any{
		"success":   true,
		"triggered": true,
		"message":   "已在后台触发下载器已完成文件扫描与整理",
	}), nil
}

func (s *Server) toolSiteList(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	activeOnly, err := optionalBool(args, "active_only", false)
	if err != nil {
		return "", err
	}
	if s.backend.Site == nil {
		return "", errors.New("站点后端未装配")
	}
	sites, err := s.backend.Site.List(ctx, activeOnly)
	if err != nil {
		return "", err
	}
	if sites == nil {
		sites = []SiteSummary{}
	}
	return mustJSON(map[string]any{"total": len(sites), "sites": sites}), nil
}

func (s *Server) toolWorkflowList(ctx context.Context, _ map[string]any, _ *Principal) (string, error) {
	if s.backend.Workflow == nil {
		return "", errors.New("工作流后端未装配")
	}
	wfs, err := s.backend.Workflow.List(ctx)
	if err != nil {
		return "", err
	}
	if wfs == nil {
		wfs = []WorkflowSummary{}
	}
	return mustJSON(map[string]any{"total": len(wfs), "workflows": wfs}), nil
}

func (s *Server) toolWorkflowRun(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	wid, ok, err := optionalPositiveInt(args, "id")
	if err != nil || !ok {
		return "", invalidArg("缺少必填参数 id（正整数）")
	}
	fromBegin, err := optionalBool(args, "from_begin", true)
	if err != nil {
		return "", err
	}
	if s.backend.Workflow == nil {
		return "", errors.New("工作流后端未装配")
	}
	wf, err := s.backend.Workflow.Get(ctx, int64(wid))
	if err != nil {
		return "", err
	}
	if wf == nil {
		return "", invalidArg("工作流不存在：%d", wid)
	}
	success, msg, err := s.backend.Workflow.Run(ctx, int64(wid), fromBegin)
	if err != nil {
		return "", err
	}
	return mustJSON(map[string]any{
		"success": success,
		"id":      wid,
		"name":    wf.Name,
		"message": msg,
	}), nil
}

func (s *Server) toolSystemStatus(ctx context.Context, _ map[string]any, _ *Principal) (string, error) {
	var subCount, dlCount, siteCount, queueCount int
	if s.backend.Subscribe != nil {
		if subs, err := s.backend.Subscribe.List(ctx, ""); err == nil {
			subCount = len(subs)
		}
	}
	if s.backend.Download != nil {
		if dls, err := s.backend.Download.List(ctx, ""); err == nil {
			dlCount = len(dls)
		}
	}
	if s.backend.Site != nil {
		if sites, err := s.backend.Site.List(ctx, true); err == nil {
			siteCount = len(sites)
		}
	}
	if s.backend.Transfer != nil {
		if jobs, err := s.backend.Transfer.Queue(ctx); err == nil {
			for _, j := range jobs {
				queueCount += len(j.Tasks)
			}
		}
	}
	hasVariant := false
	if s.backend.TVRenameFormatHasVariant != nil {
		hasVariant = s.backend.TVRenameFormatHasVariant()
	}
	return mustJSON(map[string]any{
		"version":                      s.backend.version(),
		"subscribe_count":              subCount,
		"downloading_count":            dlCount,
		"active_site_count":            siteCount,
		"transfer_queue_count":         queueCount,
		"tv_rename_format_has_variant": hasVariant,
	}), nil
}

func (s *Server) toolSystemLogs(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	scope, err := optionalString(args, "scope")
	if err != nil {
		return "", err
	}
	if scope == "" {
		scope = domain.ScopeAll
	}
	levelRaw, err := optionalString(args, "level")
	if err != nil {
		return "", err
	}
	level, err := normalizeMCPLogLevel(levelRaw)
	if err != nil {
		return "", err
	}
	q, err := optionalString(args, "q")
	if err != nil {
		return "", err
	}
	subID, hasSub, err := optionalPositiveInt(args, "subscribe_id")
	if err != nil {
		return "", err
	}
	wfID, hasWF, err := optionalPositiveInt(args, "workflow_id")
	if err != nil {
		return "", err
	}
	limit, err := clampIntArg(args, "limit", 50, 1, 200)
	if err != nil {
		return "", err
	}
	if s.backend.Logs == nil {
		return "", errors.New("日志后端未装配")
	}
	qp := domain.LogQueryParams{
		Scope:   scope,
		Level:   level,
		Keyword: q,
		Limit:   limit,
	}
	if hasSub {
		qp.SubID = strconv.Itoa(subID)
	}
	if hasWF {
		qp.WorkflowID = strconv.Itoa(wfID)
	}
	res, err := s.backend.Logs.Query(ctx, qp)
	if err != nil {
		return "", err
	}
	items := []domain.LogRecord{}
	hasMore := false
	if res != nil {
		hasMore = res.HasMore
		if res.Items != nil {
			items = res.Items
		}
	}
	return mustJSON(map[string]any{
		"scope":    scope,
		"returned": len(items),
		"has_more": hasMore,
		"items":    items,
	}), nil
}

func normalizeMCPCloudStorage(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return "u115", nil
	}
	switch s {
	case "u115", "115":
		return "u115", nil
	case "u139", "139", "139yun", "cloud139":
		return "u139", nil
	case "local":
		return "", invalidArg("云盘工具严禁访问 local 本地存储，仅允许 u115 或 u139")
	default:
		return "", invalidArg("不支持的云盘存储类型：%s（仅允许 u115 或 u139）", raw)
	}
}

func hasCloudParentTraversal(p string) bool {
	if p == "" {
		return false
	}
	if strings.Contains(p, "\\") || strings.ContainsRune(p, 0) {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == ".." {
			return true
		}
	}
	return false
}

func normalizeCloudGuardPath(p string) string {
	s := strings.TrimSpace(p)
	if s == "" || s == "/" || s == "0" {
		return "/"
	}
	if !strings.HasPrefix(s, "/") {
		s = "/" + s
	}
	s = strings.TrimRight(s, "/")
	if s == "" {
		return "/"
	}
	return s
}

func (s *Server) toolCloudOfflineSubmit(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	singleURL, err := optionalString(args, "url")
	if err != nil {
		return "", err
	}
	batchURLs, err := optionalStringSlice(args, "urls")
	if err != nil {
		return "", err
	}
	wpPathID, err := optionalString(args, "wp_path_id")
	if err != nil {
		return "", err
	}
	savePath, err := optionalString(args, "save_path")
	if err != nil {
		return "", err
	}
	targetCID, err := optionalString(args, "target_cid")
	if err != nil {
		return "", err
	}
	if savePath != "" && hasCloudParentTraversal(savePath) {
		return "", invalidArg("save_path 不能包含路径穿越（..）或非法字符")
	}

	links := make([]string, 0, 1+len(batchURLs))
	if singleURL != "" {
		links = append(links, singleURL)
	}
	for _, u := range batchURLs {
		if trimmed := strings.TrimSpace(u); trimmed != "" {
			links = append(links, trimmed)
		}
	}
	if len(links) == 0 {
		return "", invalidArg("url 与 urls 至少提供一条有效 magnet: 或 ed2k:// 链接")
	}
	if len(links) > 20 {
		return "", invalidArg("单次最多提交 20 条 115 离线链接，当前=%d", len(links))
	}
	for _, link := range links {
		lower := strings.ToLower(link)
		if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
			return "", invalidArg("115 离线下载仅支持 magnet: 或 ed2k:// 链接；私有 PT 站或 HTTP .torrent 链接请使用 download_add 推送至 BT/PT 下载器")
		}
		if !strings.HasPrefix(lower, "magnet:?") && !strings.HasPrefix(lower, "ed2k://") {
			return "", invalidArg("不支持的离线链接协议（仅支持 magnet: 与 ed2k://）")
		}
	}
	if s.backend.Cloud == nil {
		return "", errors.New("云盘离线后端未装配")
	}
	res, err := s.backend.Cloud.SubmitOffline(ctx, links, wpPathID, savePath, targetCID)
	if err != nil {
		return "", err
	}
	if res == nil {
		res = &CloudOfflineSubmitResult{}
	}
	if res.Submitted == nil {
		res.Submitted = []CloudOfflineSubmitItem{}
	}
	if res.Duplicated == nil {
		res.Duplicated = []CloudOfflineSubmitItem{}
	}
	if res.Failed == nil {
		res.Failed = []CloudOfflineSubmitItem{}
	}
	return mustJSON(map[string]any{
		"success":    len(res.Submitted) > 0 || (len(res.Duplicated) > 0 && len(res.Failed) == 0),
		"total":      len(links),
		"submitted":  res.Submitted,
		"duplicated": res.Duplicated,
		"failed":     res.Failed,
		"wp_path_id": res.WPPathID,
		"target_cid": res.TargetCID,
		"quota":      res.Quota,
	}), nil
}

func (s *Server) toolCloudOfflineTasks(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	status, err := optionalString(args, "status")
	if err != nil {
		return "", err
	}
	status = strings.ToLower(status)
	if status != "" && status != "pending" && status != "completed" && status != "failed" && status != "transferred" {
		return "", invalidArg("status 仅支持 pending/completed/failed/transferred")
	}
	refresh, err := optionalBool(args, "refresh", false)
	if err != nil {
		return "", err
	}
	limit, err := clampIntArg(args, "limit", 20, 1, 100)
	if err != nil {
		return "", err
	}
	if s.backend.Cloud == nil {
		return "", errors.New("云盘离线后端未装配")
	}
	items, refreshed, quota, err := s.backend.Cloud.ListOfflineTasks(ctx, status, refresh, limit)
	if err != nil {
		return "", err
	}
	if items == nil {
		items = []CloudOfflineTask{}
	}
	out := map[string]any{
		"total":     len(items),
		"refreshed": refreshed,
		"items":     items,
	}
	if quota != nil {
		out["quota"] = quota
	}
	return mustJSON(out), nil
}

func (s *Server) toolCloudFilesList(ctx context.Context, args map[string]any, _ *Principal) (string, error) {
	storageRaw, err := optionalString(args, "storage")
	if err != nil {
		return "", err
	}
	storage, err := normalizeMCPCloudStorage(storageRaw)
	if err != nil {
		return "", err
	}
	cloudPath, err := optionalString(args, "path")
	if err != nil {
		return "", err
	}
	if hasCloudParentTraversal(cloudPath) {
		return "", invalidArg("path 不能包含路径穿越（..）或非法字符")
	}
	fileID, err := optionalString(args, "fileid")
	if err != nil {
		return "", err
	}
	limit, err := clampIntArg(args, "limit", 50, 1, 200)
	if err != nil {
		return "", err
	}
	if s.backend.Cloud == nil {
		return "", errors.New("云盘文件后端未装配")
	}
	items, err := s.backend.Cloud.ListCloudFiles(ctx, storage, cloudPath, fileID, limit)
	if err != nil {
		return "", err
	}
	if items == nil {
		items = []CloudFileItem{}
	}
	return mustJSON(map[string]any{
		"storage":  storage,
		"path":     normalizeCloudGuardPath(cloudPath),
		"fileid":   fileID,
		"returned": len(items),
		"items":    items,
	}), nil
}

func (s *Server) toolCloudFilesDelete(ctx context.Context, args map[string]any, principal *Principal) (string, error) {
	// 严格单目标：禁止任何批量数组参数
	for _, forbidden := range []string{"fileids", "file_ids", "paths", "items", "targets"} {
		if _, exists := args[forbidden]; exists {
			return "", invalidArg("cloud_files_delete 每次仅允许操作单个目标，禁止批量删除参数：%s", forbidden)
		}
	}
	storageRaw, err := optionalString(args, "storage")
	if err != nil {
		return "", err
	}
	storage, err := normalizeMCPCloudStorage(storageRaw)
	if err != nil {
		return "", err
	}
	fileID, err := optionalString(args, "fileid")
	if err != nil {
		return "", err
	}
	cloudPath, err := optionalString(args, "path")
	if err != nil {
		return "", err
	}
	if hasCloudParentTraversal(cloudPath) {
		return "", invalidArg("path 不能包含路径穿越（..）或非法字符")
	}
	if fileID == "0" || (cloudPath != "" && normalizeCloudGuardPath(cloudPath) == "/") {
		return "", invalidArg("禁止删除云盘根目录（/ 或 0）")
	}
	allowDir, err := optionalBool(args, "allow_dir", false)
	if err != nil {
		return "", err
	}
	dryRun, err := optionalBool(args, "dry_run", true)
	if err != nil {
		return "", err
	}
	confirmToken, err := optionalString(args, "confirm_token")
	if err != nil {
		return "", err
	}
	if s.backend.Cloud == nil {
		return "", errors.New("云盘文件后端未装配")
	}

	if dryRun {
		if fileID == "" && cloudPath == "" {
			return "", invalidArg("dry_run=true 预览时 fileid 与 path 至少提供一个")
		}
		preview, err := s.backend.Cloud.PreviewDeleteCloudFile(ctx, storage, cloudPath, fileID, allowDir)
		if err != nil {
			return "", err
		}
		if preview == nil || strings.TrimSpace(preview.FileID) == "" || strings.TrimSpace(preview.FileID) == "0" {
			return "", invalidArg("未能解析出合法的非根云盘目标 fileid")
		}
		if normalizeCloudGuardPath(preview.Path) == "/" {
			return "", invalidArg("禁止删除云盘根目录")
		}
		if preview.IsDir && !allowDir {
			return "", invalidArg("目标 %q 为目录，默认禁止删除目录；如确需删除请显式传入 allow_dir=true 并二次确认", preview.Path)
		}
		token, expiresAt, err := s.issueCloudDeleteToken(principal, preview)
		if err != nil {
			return "", err
		}
		return mustJSON(map[string]any{
			"dry_run":               true,
			"storage":               preview.Storage,
			"fileid":                preview.FileID,
			"name":                  preview.Name,
			"path":                  preview.Path,
			"is_dir":                preview.IsDir,
			"size":                  preview.Size,
			"child_count":           preview.ChildCount,
			"child_count_truncated": preview.ChildCountTruncate,
			"recycle_bin":           true,
			"confirm_token":         token,
			"expires_at":            expiresAt.Format("2006-01-02T15:04:05Z07:00"),
			"message":               "预览通过：请向用户核对目标路径、类型与影响范围后，携带精确 fileid 与 confirm_token（120 秒内一次性有效）以 dry_run=false 执行移入回收站",
		}), nil
	}

	// 第二阶段：必须提供精确 fileid + 一次性 confirm_token
	if fileID == "" {
		return "", invalidArg("执行真实删除（dry_run=false）必须显式提供与预览完全一致的 fileid")
	}
	consumed, err := s.consumeCloudDeleteToken(principal, confirmToken, storage, fileID, cloudPath, allowDir)
	if err != nil {
		return "", err
	}
	res, err := s.backend.Cloud.DeleteCloudFile(ctx, principal.Username, principal.KeyID, consumed.storage, consumed.fileID, consumed.path, consumed.isDir)
	if err != nil {
		return "", err
	}
	if res == nil {
		res = &CloudDeleteResult{
			Success:    true,
			Storage:    consumed.storage,
			FileID:     consumed.fileID,
			Path:       consumed.path,
			IsDir:      consumed.isDir,
			RecycleBin: true,
			Message:    "已移入云盘回收站",
		}
	}
	return mustJSON(res), nil
}

// ==================== 序列化与参数校验工具 ====================

func serializeSubscribeCompact(sub SubscribeRecord) map[string]any {
	return map[string]any{
		"id":                    sub.ID,
		"name":                  sub.Name,
		"year":                  sub.Year,
		"type":                  sub.Type,
		"season":                sub.Season,
		"tmdbid":                sub.TMDBID,
		"media_source":          sub.MediaSource,
		"media_id":              sub.MediaID,
		"state":                 sub.State,
		"total_episode":         sub.TotalEpisode,
		"start_episode":         sub.StartEpisode,
		"lack_episode":          sub.LackEpisode,
		"best_version":          sub.BestVersion,
		"include_variants":      sub.IncludeVariants,
		"include_variant_types": sub.IncludeVariantTypes,
		"quality":               sub.Quality,
		"resolution":            sub.Resolution,
		"include":               sub.Include,
		"exclude":               sub.Exclude,
		"filter_groups":         sub.FilterGroups,
		"last_update":           sub.LastUpdate,
	}
}

func serializeMetaSummary(meta *domain.ParsedMedia) map[string]any {
	if meta == nil {
		return nil
	}
	return map[string]any{
		"name":            meta.Title,
		"cn_name":         meta.CNName,
		"en_name":         meta.ENName,
		"year":            meta.Year,
		"type":            string(meta.Type),
		"season":          meta.BeginSeason,
		"episode":         meta.BeginEpisode,
		"episode_end":     meta.EndEpisode,
		"part":            meta.Part,
		"content_variant": string(meta.ContentVariant),
		"resolution":      meta.ResourcePix,
		"resource_type":   meta.ResourceType,
		"video_codec":     meta.VideoEncode,
		"audio_codec":     meta.AudioEncode,
		"effect":          meta.ResourceEffect,
		"web_source":      meta.WebSource,
		"release_group":   meta.ResourceTeam,
	}
}

func serializeMediaSummary(media *domain.MediaInfo) map[string]any {
	if media == nil {
		return nil
	}
	return map[string]any{
		"title":        media.Title,
		"year":         media.Year,
		"type":         string(media.Type),
		"category":     media.Category,
		"tmdb_id":      media.TMDBID,
		"douban_id":    media.DoubanID,
		"bangumi_id":   media.BangumiID,
		"imdb_id":      media.IMDBID,
		"media_source": media.Source,
		"vote_average": media.VoteAverage,
		"overview":     truncateRunes(media.Overview, 200),
	}
}

func truncateRunes(s string, maxLen int) string {
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	return string(r[:maxLen])
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return "{}"
	}
	return string(b)
}

func requireNonEmptyString(args map[string]any, key string) (string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", invalidArg("缺少必填参数 %s", key)
	}
	s, isStr := raw.(string)
	if !isStr || strings.TrimSpace(s) == "" {
		return "", invalidArg("缺少必填参数 %s", key)
	}
	return strings.TrimSpace(s), nil
}

func optionalString(args map[string]any, key string) (string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return "", nil
	}
	s, isStr := raw.(string)
	if !isStr {
		return "", invalidArg("%s 必须为字符串", key)
	}
	return strings.TrimSpace(s), nil
}

func optionalBool(args map[string]any, key string, def bool) (bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def, nil
	}
	b, isBool := raw.(bool)
	if !isBool {
		return false, invalidArg("%s 必须为布尔值", key)
	}
	return b, nil
}

func strictIntFromJSON(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case json.Number:
		n, err := x.Int64()
		return int(n), err == nil
	case float64:
		if x == math.Trunc(x) && !math.IsInf(x, 0) && !math.IsNaN(x) {
			return int(x), true
		}
		return 0, false
	default:
		return 0, false
	}
}

func optionalPositiveInt(args map[string]any, key string) (int, bool, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return 0, false, nil
	}
	n, valid := strictIntFromJSON(raw)
	if !valid || n <= 0 {
		return 0, false, invalidArg("%s 必须为正整数", key)
	}
	return n, true, nil
}

func optionalNonNegIntPtr(args map[string]any, key string) (*int, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	n, valid := strictIntFromJSON(raw)
	if !valid || n < 0 {
		return nil, invalidArg("%s 必须为非负整数", key)
	}
	return &n, nil
}

func clampIntArg(args map[string]any, key string, def, minVal, maxVal int) (int, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return def, nil
	}
	n, valid := strictIntFromJSON(raw)
	if !valid {
		return 0, invalidArg("%s 必须为整数", key)
	}
	if n < minVal || n > maxVal {
		return 0, invalidArg("%s 取值必须在 %d 到 %d 之间", key, minVal, maxVal)
	}
	return n, nil
}

func optionalMediaType(args map[string]any, key string) (domain.MediaType, error) {
	s, err := optionalString(args, key)
	if err != nil || s == "" {
		return "", err
	}
	mt := domain.NormalizeMediaType(s)
	if mt == domain.MediaTypeUnknown {
		return "", invalidArg("不支持的媒体类型：%s，仅支持 电影/电视剧", s)
	}
	return mt, nil
}

func optionalSearchMediaType(args map[string]any) (domain.MediaType, error) {
	raw, err := optionalString(args, "type")
	if err != nil {
		return "", err
	}
	if raw == "" {
		raw, err = optionalString(args, "media_type")
		if err != nil {
			return "", err
		}
	}
	if raw == "" {
		return domain.MediaTypeUnknown, nil
	}
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "all", "unknown", "media", "全部", "未知":
		return domain.MediaTypeUnknown, nil
	}
	mt := domain.NormalizeMediaType(raw)
	if mt != domain.MediaTypeMovie && mt != domain.MediaTypeTV {
		return "", invalidArg("不支持的媒体类型：%s，仅支持 电影/电视剧", raw)
	}
	return mt, nil
}

// normalizeMCPMetadataSource 校验 MCP media_search / media_recognize 的 source 白名单，对齐 metadata.IsValidSearchSource。
func normalizeMCPMetadataSource(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "", "tmdb", "themoviedb", "douban", "bangumi", "anilist":
		return s, nil
	default:
		return "", invalidArg("不支持的元数据数据源：%s，仅支持 themoviedb/tmdb/douban/bangumi/anilist", raw)
	}
}

// normalizeMCPLogLevel 校验 MCP system_logs 的 level 枚举白名单。
func normalizeMCPLogLevel(raw string) (string, error) {
	s := strings.ToUpper(strings.TrimSpace(raw))
	switch s {
	case "":
		return "", nil
	case "DEBUG", "INFO", "WARN", "ERROR":
		return s, nil
	case "WARNING":
		return "WARN", nil
	default:
		return "", invalidArg("不支持的日志级别：%s，仅支持 DEBUG/INFO/WARN/WARNING/ERROR", raw)
	}
}

func optionalPositiveInt64Slice(args map[string]any, key string) ([]int64, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	arr, isArr := raw.([]any)
	if !isArr {
		return nil, invalidArg("%s 必须为正整数数组", key)
	}
	out := make([]int64, 0, len(arr))
	for _, item := range arr {
		n, valid := strictIntFromJSON(item)
		if !valid || n <= 0 {
			return nil, invalidArg("%s 必须为正整数数组", key)
		}
		out = append(out, int64(n))
	}
	return out, nil
}

func optionalStringSlice(args map[string]any, key string) ([]string, error) {
	raw, ok := args[key]
	if !ok || raw == nil {
		return nil, nil
	}
	if ss, isStrSlice := raw.([]string); isStrSlice {
		return append([]string(nil), ss...), nil
	}
	arr, isArr := raw.([]any)
	if !isArr {
		return nil, invalidArg("%s 必须为字符串数组", key)
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, isStr := item.(string)
		if !isStr {
			return nil, invalidArg("%s 必须为字符串数组", key)
		}
		out = append(out, s)
	}
	return out, nil
}
