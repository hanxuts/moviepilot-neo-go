package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/chain"
	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestIssue64RichTemplatesReceiveTMDBLinksReleaseGroupAndSubscribeURLs(t *testing.T) {
	ctx := context.Background()
	app, _, authReq, cleanup := newTestAppAndAuth(t)
	defer cleanup()

	var (
		mu       sync.Mutex
		requests []string
	)
	mockTG := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		requests = append(requests, r.URL.Path+"|"+string(raw))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":6401}}`))
	}))
	defer mockTG.Close()

	// 配置覆盖全部 3 个场景的定制 Rich HTML 模板（包含标题 TMDB 超链接、已入库小组/流媒体源/变体、添加订阅链接区域、已完成订阅链接表格行）
	customTemplates := map[string]any{
		"organizeSuccess": "{'title': '{{ title_year }} 已入库', 'text': '小组：{{ releaseGroup }}', 'telegram_rich_html': '<p><b>{%- if tmdbid -%}<a href=\"https://www.themoviedb.org/{% if type == \"电视剧\" %}tv{% else %}movie{% endif %}/{{ tmdbid }}\">{{ title_year | e }}</a>{%- else -%}{{ title_year | e }}{%- endif -%}{% if variant %} [{{ variant | e }}]{% endif %}</b> · {{ season_episode | e }} 已入库</p><table striped compact><tr><td>小组</td><td><code>{{ releaseGroup | e }}</code></td></tr><tr><td>别称</td><td><code>{{ resource_team | e }}</code></td></tr><tr><td>质量</td><td><code>{% if webSource %}{{ webSource | e }} {% endif %}{{ resource_term | e }}</code></td></tr></table>'}",
		"subscribeAdded":  "{'title': '{{ title_year }} 已添加订阅', 'text': '类型：{{ type }}', 'telegram_rich_html': '<p><b>{%- if tmdbid -%}<a href=\"https://www.themoviedb.org/{% if type == \"电视剧\" %}tv{% else %}movie{% endif %}/{{ tmdbid }}\">{{ title_year | e }}</a>{%- else -%}{{ title_year | e }}{%- endif -%}</b> · 已添加订阅</p>{%- if page_url -%}<hr/><p><b>链接</b>：<a href=\"{{ page_url | e }}\">查看 TMDB</a></p>{%- endif -%}'}",
		"subscribeComplete": "{'title': '{{ title_year }} 已完成{{ msgstr }}', 'text': '评分：{{ vote_average }}', 'telegram_rich_html': '<p><b>{%- if tmdbid -%}<a href=\"https://www.themoviedb.org/{% if type == \"电视剧\" %}tv{% else %}movie{% endif %}/{{ tmdbid }}\">{{ title_year | e }}</a>{%- else -%}{{ title_year | e }}{%- endif -%}</b> · 已完成订阅</p><table striped compact>{%- if page_url -%}<tr><td>链接</td><td><a href=\"{{ page_url | e }}\">TMDB 详情</a></td></tr>{%- endif -%}</table>'}",
	}
	tplRes := authReq(http.MethodPost, "/api/v1/system/setting/NotificationTemplates", customTemplates)
	if tplRes.StatusCode != http.StatusOK {
		t.Fatalf("保存 NotificationTemplates 失败: %d", tplRes.StatusCode)
	}
	tplRes.Body.Close()

	notifRes := authReq(http.MethodPost, "/api/v1/system/setting/Notifications", []map[string]any{
		{
			"name":    "TG-Issue64",
			"type":    "telegram",
			"enabled": true,
			"switchs": []string{"订阅", "整理入库"},
			"config": map[string]any{
				"TELEGRAM_TOKEN":        "123:ISSUE64_TEST_TOK",
				"TELEGRAM_CHAT_ID":      "999064",
				"TELEGRAM_API_URL":      mockTG.URL,
				"TELEGRAM_RICH_MESSAGE": true,
			},
		},
	})
	if notifRes.StatusCode != http.StatusOK {
		t.Fatalf("保存 Notifications 失败: %d", notifRes.StatusCode)
	}
	notifRes.Body.Close()

	waitUntil(t, 2*time.Second, "等待 TG-Issue64 加载", func() bool {
		for _, ch := range app.Notifier.Channels() {
			if ch == "tg-issue64" {
				return true
			}
		}
		return false
	})

	// 场景 1：已入库（同批两集，首集缺 ReleaseGroup，次集带 ReleaseGroup，验证批次补齐 + TMDB 标题超链接 + 小组）
	rel1, _ := domain.NewMediaRelPath("电视剧/示例剧集 (2024)/Season 01/示例剧集 - S01E01.mkv")
	rel2, _ := domain.NewMediaRelPath("电视剧/示例剧集 (2024)/Season 01/示例剧集 - S01E02.mkv")
	app.Bus.Publish(ctx, domain.EventTransferComplete, chain.TransferCompleteEventPayload{
		TMDBID:       200001,
		Title:        "示例剧集",
		Year:         "2024",
		Season:       1,
		Episodes:     []int{1},
		MediaType:    domain.MediaTypeTV,
		MediaRelPath: rel1,
	})
	app.Bus.Publish(ctx, domain.EventTransferComplete, chain.TransferCompleteEventPayload{
		TMDBID:         200001,
		Title:          "示例剧集",
		Year:           "2024",
		Season:         1,
		Episodes:       []int{2},
		MediaType:      domain.MediaTypeTV,
		MediaRelPath:   rel2,
		ReleaseGroup:   "SampleGroup",
		WebSource:      "TX",
		ResourceTerm:   "2160p WEB-DL H265 DDP 2.0",
		AudioCodec:     "DDP 2.0",
		ContentVariant: domain.ContentVariant("Pure"),
	})

	// 场景 2：添加订阅（TV 剧集）
	app.Bus.Publish(ctx, domain.EventSubscribeAdded, &chain.SubscribeRecord{
		ID:     641,
		Name:   "示例剧集",
		Year:   "2024",
		Type:   domain.MediaTypeTV,
		Season: 1,
		TMDBID: 200002,
	})

	// 场景 3：已完成订阅（电影）
	app.Bus.Publish(ctx, domain.EventSubscribeComplete, &chain.SubscribeRecord{
		ID:     642,
		Name:   "示例电影",
		Year:   "2024",
		Type:   domain.MediaTypeMovie,
		TMDBID: 100003,
		Vote:   8.5,
	})

	waitUntil(t, 4*time.Second, "等待全部 3 条 Rich 通知送达", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(requests) >= 3
	})

	mu.Lock()
	rawReqs := append([]string(nil), requests...)
	mu.Unlock()

	if len(rawReqs) != 3 {
		t.Fatalf("期望收到 3 条通知，实际=%d:\n%s", len(rawReqs), strings.Join(rawReqs, "\n"))
	}

	var htmlBodies []string
	for _, raw := range rawReqs {
		parts := strings.SplitN(raw, "|", 2)
		if len(parts) != 2 {
			continue
		}
		var payload struct {
			RichMessage struct {
				HTML string `json:"html"`
			} `json:"rich_message"`
		}
		if err := json.Unmarshal([]byte(parts[1]), &payload); err == nil && payload.RichMessage.HTML != "" {
			htmlBodies = append(htmlBodies, payload.RichMessage.HTML)
		}
	}
	joined := strings.Join(htmlBodies, "\n")

	// 验证场景 1：已入库标题 TMDB 超链接 + 小组（releaseGroup & resource_team）+ webSource + variant
	if !strings.Contains(joined, `<a href="https://www.themoviedb.org/tv/200001">示例剧集 (2024)</a> [Pure]`) {
		t.Fatalf("已入库通知缺少标题 TMDB 超链接或变体标签:\n%s", joined)
	}
	if !strings.Contains(joined, `<td>小组</td><td><code>SampleGroup</code></td>`) || !strings.Contains(joined, `<td>别称</td><td><code>SampleGroup</code></td>`) {
		t.Fatalf("已入库通知未正确渲染小组字段:\n%s", joined)
	}
	if !strings.Contains(joined, `<td>质量</td><td><code>TX 2160p WEB-DL H265 DDP 2.0</code></td>`) {
		t.Fatalf("已入库通知未正确渲染 webSource + resource_term:\n%s", joined)
	}

	// 验证场景 2：添加订阅标题 TMDB 超链接 + 链接区域
	if !strings.Contains(joined, `<a href="https://www.themoviedb.org/tv/200002">示例剧集 (2024)</a>`) {
		t.Fatalf("添加订阅通知缺少标题 TMDB 超链接:\n%s", joined)
	}
	if !strings.Contains(joined, `<a href="https://www.themoviedb.org/tv/200002">查看 TMDB</a>`) {
		t.Fatalf("添加订阅通知链接区域未渲染出链接:\n%s", joined)
	}

	// 验证场景 3：已完成订阅标题 TMDB 超链接 + 链接表格行
	if !strings.Contains(joined, `<a href="https://www.themoviedb.org/movie/100003">示例电影 (2024)</a>`) {
		t.Fatalf("已完成订阅通知缺少标题 TMDB 超链接:\n%s", joined)
	}
	if !strings.Contains(joined, `<tr><td>链接</td><td><a href="https://www.themoviedb.org/movie/100003">TMDB 详情</a></td></tr>`) {
		t.Fatalf("已完成订阅通知未渲染出链接表格行:\n%s", joined)
	}
}
