package db

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestBatchH09_Loop402_QueryMediaServerPresenceServerFilter(t *testing.T) {
	ctx := context.Background()
	d, err := Open(ctx, Config{Type: "sqlite", SQLitePath: filepath.Join(t.TempDir(), "loop402_ms.db")})
	if err != nil {
		t.Fatalf("Open sqlite 失败: %v", err)
	}
	defer d.Close()

	rows := []MediaServerItemRow{
		{
			Server:     "EmbyOnline",
			Library:    "TV",
			ItemID:     "tv-1",
			ItemType:   string(domain.MediaTypeTV),
			Title:      "Demo Series",
			Year:       "2025",
			TMDBID:     500101,
			SeasonInfo: map[int][]int{1: {1, 2}},
		},
		{
			Server:     "EmbyOffline",
			Library:    "TV",
			ItemID:     "tv-2",
			ItemType:   string(domain.MediaTypeTV),
			Title:      "Demo Series",
			Year:       "2025",
			TMDBID:     500101,
			SeasonInfo: map[int][]int{1: {3, 4}},
		},
		{
			Server:   "EmbyOffline",
			Library:  "Movies",
			ItemID:   "mv-2",
			ItemType: string(domain.MediaTypeMovie),
			Title:    "Offline Movie",
			Year:     "2024",
			TMDBID:   500202,
		},
	}
	if err := d.UpsertMediaServerItems(ctx, rows); err != nil {
		t.Fatalf("UpsertMediaServerItems 失败: %v", err)
	}

	// 1. 不传 server 参数：合并全部服务器快照
	allPres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 500101, "", "Demo Series", "2025")
	if err != nil {
		t.Fatalf("全量 QueryMediaServerPresence 失败: %v", err)
	}
	if !reflect.DeepEqual(allPres.SeasonEpisodes[1], []int{1, 2, 3, 4}) {
		t.Fatalf("期望全量合并 [1,2,3,4]，实际=%v", allPres.SeasonEpisodes[1])
	}

	// 2. 指定离线实例：仅返回 EmbyOffline 的 [3,4]，绝不混入 EmbyOnline 的 [1,2]
	offlinePres, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeTV, 500101, "", "Demo Series", "2025", "EmbyOffline", " EmbyOffline ", "")
	if err != nil {
		t.Fatalf("按 server 过滤 QueryMediaServerPresence 失败: %v", err)
	}
	if !reflect.DeepEqual(offlinePres.SeasonEpisodes[1], []int{3, 4}) {
		t.Fatalf("期望仅返回离线实例快照 [3,4]，实际=%v", offlinePres.SeasonEpisodes[1])
	}

	// 3. 电影按 server 过滤：EmbyOnline 无此片，EmbyOffline 命中
	mvOnline, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 500202, "", "Offline Movie", "2024", "EmbyOnline")
	if err != nil || mvOnline.MovieExists {
		t.Fatalf("EmbyOnline 不应命中 Offline Movie: pres=%+v err=%v", mvOnline, err)
	}
	mvOffline, err := d.QueryMediaServerPresence(ctx, domain.MediaTypeMovie, 500202, "", "Offline Movie", "2024", "EmbyOffline")
	if err != nil || !mvOffline.MovieExists {
		t.Fatalf("EmbyOffline 应命中 Offline Movie: pres=%+v err=%v", mvOffline, err)
	}
}
