package chain

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/indexer"
)

// ---------- 测试桩 ----------

type mockHistoryStore struct {
	mu      sync.Mutex
	nextID  int64
	records []*TransferHistoryRecord
}

func (h *mockHistoryStore) InsertTransferHistory(_ context.Context, rec *TransferHistoryRecord) (int64, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.nextID++
	cp := *rec
	cp.ID = h.nextID
	h.records = append(h.records, &cp)
	return cp.ID, nil
}

type mockSubRepo struct {
	mu        sync.Mutex
	nextID    int64
	subs      map[int64]*SubscribeRecord
	archived  map[int64]*SubscribeRecord
	blacklist map[string]DownloadFailureRecord
}

func newMockSubRepo() *mockSubRepo {
	return &mockSubRepo{
		subs:      make(map[int64]*SubscribeRecord),
		archived:  make(map[int64]*SubscribeRecord),
		blacklist: make(map[string]DownloadFailureRecord),
	}
}

func (r *mockSubRepo) GetSubscribe(_ context.Context, id int64) (*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s, ok := r.subs[id]
	if !ok {
		return nil, nil
	}
	cp := *s
	return &cp, nil
}
func (r *mockSubRepo) ListActiveSubscribes(_ context.Context) ([]*SubscribeRecord, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*SubscribeRecord
	for _, s := range r.subs {
		cp := *s
		out = append(out, &cp)
	}
	return out, nil
}
func (r *mockSubRepo) CreateSubscribe(_ context.Context, sub *SubscribeRecord) (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.nextID++
	cp := *sub
	cp.ID = r.nextID
	r.subs[cp.ID] = &cp
	return cp.ID, nil
}
func (r *mockSubRepo) SaveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sub
	r.subs[cp.ID] = &cp
	return nil
}
func (r *mockSubRepo) ArchiveSubscribe(_ context.Context, sub *SubscribeRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cp := *sub
	r.archived[cp.ID] = &cp
	delete(r.subs, cp.ID)
	return nil
}
func (r *mockSubRepo) RecordDownloadFailure(_ context.Context, rec DownloadFailureRecord) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.blacklist[rec.Fingerprint] = rec
	if rec.InfoHash != "" {
		r.blacklist[strings.ToLower(rec.InfoHash)] = rec
	}
	return nil
}
func (r *mockSubRepo) IsDownloadBlacklisted(_ context.Context, fp string, now time.Time) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	rec, ok := r.blacklist[strings.ToLower(fp)]
	if !ok {
		return false, nil
	}
	return now.Before(rec.CooldownEnd), nil
}

type mockDispatcher struct {
	mu         sync.Mutex
	dispatched []domain.TorrentInfo
	cancelled  []string
	active     []StalledDownloadItem
}

func (d *mockDispatcher) DispatchDownload(_ context.Context, _ *SubscribeRecord, tor domain.TorrentInfo, _ string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.dispatched = append(d.dispatched, tor)
	if tor.InfoHash != "" {
		return tor.InfoHash, nil
	}
	return TorrentFingerprint(tor), nil
}
func (d *mockDispatcher) CancelDownload(_ context.Context, _, hash string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.cancelled = append(d.cancelled, hash)
	return nil
}
func (d *mockDispatcher) ListActiveDownloads(_ context.Context) ([]StalledDownloadItem, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]StalledDownloadItem(nil), d.active...), nil
}

type mockScoringFilter struct{}

func (f *mockScoringFilter) Evaluate(_ context.Context, _ string, parsed *domain.ParsedMedia, tor *domain.TorrentInfo) (*domain.FilterDecision, error) {
	title := ""
	if tor != nil {
		title = tor.Title
	}
	if strings.Contains(title, "CAM") || (parsed != nil && parsed.DVProfile == "DVP5") {
		return &domain.FilterDecision{
			Passed:       false,
			RejectReason: "命中 L1 红线：禁 CAM / DVP5",
			Traces:       []domain.FilterTraceItem{{Layer: "L1", Label: "禁CAM/DVP5", Passed: false, Reason: "redline"}},
		}, nil
	}
	tierIdx := 2 // 默认 1080p WEB-DL
	tierName := "Tier 3 (1080p WEB)"
	l3 := 0
	if parsed != nil {
		if parsed.ResourcePix == "2160p" && strings.EqualFold(parsed.ResourceType, "REMUX") {
			tierIdx = 0
			tierName = "Tier 1 (4K REMUX)"
		} else if parsed.ResourcePix == "2160p" {
			tierIdx = 1
			tierName = "Tier 2 (4K WEB/BD)"
		}
		if parsed.DVProfile == "DVP8" || strings.Contains(strings.ToUpper(parsed.DynamicRange), "DOVI") {
			l3 += 40
		}
		for _, st := range parsed.SubtitleTags {
			if strings.Contains(st, "中") {
				l3 += 30
			}
			if strings.Contains(st, "特效") {
				l3 += 20
			}
		}
		for _, at := range parsed.AudioTags {
			if strings.Contains(at, "国语") || strings.Contains(at, "Atmos") {
				l3 += 20
			}
		}
	}
	enc := domain.EncodePriority(3, tierIdx, l3)
	return &domain.FilterDecision{
		Passed:          true,
		TierIndex:       tierIdx,
		TierName:        tierName,
		TierCount:       3,
		L3Score:         l3,
		TotalScore:      l3,
		EncodedPriority: enc,
		Traces:          []domain.FilterTraceItem{{Layer: "L2", Label: tierName, Passed: true, Delta: l3}},
	}, nil
}

type mockMetadataGW struct {
	airDates []EpisodeAirDate
	groups   []EpisodeGroupSummary
}

func (m *mockMetadataGW) SearchMedia(_ context.Context, _ string, _ domain.MediaType, _ int) ([]domain.MediaInfo, error) {
	return nil, nil
}
func (m *mockMetadataGW) RecognizeMedia(_ context.Context, _ *domain.ParsedMedia) (*domain.MediaInfo, error) {
	return nil, nil
}
func (m *mockMetadataGW) GetMediaDetail(_ context.Context, _, _ string, _ domain.MediaType) (*domain.MediaInfo, error) {
	return nil, nil
}
func (m *mockMetadataGW) GetEpisodeAirDates(_ context.Context, _, _, _ int, _ string) ([]EpisodeAirDate, error) {
	return m.airDates, nil
}
func (m *mockMetadataGW) GetEpisodeGroups(_ context.Context, _ int) ([]EpisodeGroupSummary, error) {
	return m.groups, nil
}
func (m *mockMetadataGW) Discover(_ context.Context, _, _ string, _ map[string]string) ([]domain.MediaInfo, error) {
	return nil, nil
}

type mockPluginHook struct {
	blockNonAdmin bool
}

func (h *mockPluginHook) InvokeAuthIntercept(_ context.Context, _ string, _ bool, _ string, _ map[string]any) domain.HookDecision {
	return domain.HookDecision{Allow: true}
}
func (h *mockPluginHook) InvokeSubscribeIntercept(_ context.Context, _ string, isSuper bool, _ map[string]any) domain.HookDecision {
	if h.blockNonAdmin && !isSuper {
		return domain.HookDecision{Allow: false, Reason: "已提交管理员 TG 求片审批"}
	}
	return domain.HookDecision{Allow: true}
}

// ---------- 测试用例 ----------

func TestSubscribeChainSevenUpgradesAndLegacyContracts(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := newMockSubRepo()
	disp := &mockDispatcher{}
	filter := &mockScoringFilter{}
	metaGW := &mockMetadataGW{
		airDates: []EpisodeAirDate{
			{SeasonNumber: 1, EpisodeNumber: 1, AirDate: "2026-12-01"},
			{SeasonNumber: 1, EpisodeNumber: 2, Name: "魔法使", AirDate: "2026-12-10"},
			{SeasonNumber: 1, EpisodeNumber: 3, AirDate: "2026-12-20"}, // 超出 7 天窗口
		},
		groups: []EpisodeGroupSummary{
			{ID: "eg-1", Name: "绝对集数", EpisodeCount: 28, GroupCount: 1},
			{ID: "eg-2", Name: "分段放送", EpisodeCount: 28, GroupCount: 2},
		},
	}
	mediaChain := NewMediaChain(nil, metaGW)

	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:        repo,
		Dispatcher:  disp,
		MediaChain:  mediaChain,
		Filter:      filter,
		PluginHooks: &mockPluginHook{blockNonAdmin: true},
		CategoryRules: []SubscribeCategoryRule{
			{Category: "日番", FilterGroups: []string{"Anime4K"}, SavePath: "/media/Anime", BestVersion: true, HoldForBest: true},
		},
		SubChecker: func(_ context.Context, rel string) (bool, bool) {
			return strings.Contains(rel, "withsub"), strings.Contains(rel, "withsub")
		},
		NowFunc: func() time.Time { return now },
	})

	// 升级 7：极简 5 项首屏预设 + 番剧多剧集组提示 + 普通用户拦截/超管豁免
	preset := sc.BuildSubscribeFormPreset(context.Background(), &domain.MediaInfo{
		Type: domain.MediaTypeTV, Title: "葬送的芙莉莲", TMDBID: 209867, Category: "日番", OriginalLanguage: "ja",
	}, 1)
	if !preset.EpisodeGroupHint.ShouldHint || len(preset.FilterGroups) != 1 || !preset.HoldForBestVersion {
		t.Fatalf("升级 7 表单预设与番剧提示不符预期: %+v", preset)
	}
	if _, err := sc.AddSubscribe(context.Background(), &SubscribeRecord{Name: "普通用户求片", Username: "guest", Type: domain.MediaTypeMovie}, false, false); err == nil {
		t.Fatal("普通用户订阅应触发插件审批拦截")
	}

	epGroup := "eg-1"
	subID, err := sc.AddSubscribe(context.Background(), &SubscribeRecord{
		Name:               "葬送的芙莉莲",
		Type:               domain.MediaTypeTV,
		TMDBID:             209867,
		Season:             1,
		TotalEpisode:       3,
		StartEpisode:       1,
		BestVersion:        true,
		HoldForBestVersion: true,
		BackfillOnFirstDL:  true,
		UpgradeMinDelta:    15,
		EpisodeGroup:       &epGroup,
		MediaCategory:      "日番",
		Username:           "admin",
	}, true, false)
	if err != nil {
		t.Fatalf("超管创建订阅失败: %v", err)
	}

	// 播出日历（只读展示）：今天 2026-12-10 起未来 7 天内不把 12-20（+10 天）混入，且已播旧集不重复展示
	subObj, _ := repo.GetSubscribe(context.Background(), subID)
	sched := sc.BuildBroadcastSchedule(context.Background(), subObj, 7)
	if len(sched) != 1 || sched[0].Episode != 2 || sched[0].Date != "2026-12-10" {
		t.Fatalf("7 天播出排期异常: %+v", sched)
	}

	// 模拟第 1、2 集在途下载 + 全季包折叠 + 压制者@官组回填 + L1 淘汰与决策追踪卡
	ep1, ep2 := 1, 2
	round1, err := sc.ExecuteSubscribeSearch(context.Background(), subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.CAM.x264", InfoHash: "badcam", SiteName: "SiteA"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "1080p"},
		},
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.Plus.1080p.WEB-DL", InfoHash: "varplus", SiteName: "SiteA"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ContentVariant: domain.VariantPlus, ResourcePix: "1080p"},
		},
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.2160p.WEB-DL.H265-Enc@Audies", InfoHash: "hash_ep1_v1", SiteName: "SiteA", Seeders: 50},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "2160p", ResourceType: "WEB-DL", ReleaseGroupSource: "Enc@Audies", ResourceTeam: "Audies"},
		},
		{
			// 同轮同集更低分候选 -> 应被同轮去重拦下不双下
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.1080p.WEB-DL-Other", InfoHash: "hash_ep1_low", SiteName: "SiteB", Seeders: 100},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "1080p", ResourceType: "WEB-DL"},
		},
	})
	if err != nil {
		t.Fatalf("首轮订阅搜索失败: %v", err)
	}
	if round1.SelectedCount != 1 || round1.RejectedL1Count != 2 {
		t.Fatalf("首轮决策计数异常: %+v", round1)
	}
	// 验证 压制者@官组 自动回填
	subAfter1, _ := repo.GetSubscribe(context.Background(), subID)
	if subAfter1.Include != "Enc@Audies" {
		t.Fatalf("首次下载应自动回填 压制者@官组，实际: %q", subAfter1.Include)
	}

	// 升级 4：在途下载占坑锁——下一轮同集同档候选不得撞车连下；只有跨高档 REMUX 才抢占并取消旧任务！
	round2, _ := sc.ExecuteSubscribeSearch(context.Background(), subID, "rss", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.2160p.WEB-DL.SameTier", InfoHash: "hash_ep1_same", SiteName: "SiteB"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "2160p", ResourceType: "WEB-DL"},
		},
	})
	if round2.SelectedCount != 0 || round2.CoveredInFlight != 1 {
		t.Fatalf("在途占坑锁应拦下同集同档重复下载: %+v", round2)
	}

	// 升级 6：决策追踪卡一键强制放行被拒候选
	var rejectedID string
	for _, c := range round1.Candidates {
		if c.Outcome == "rejected_l1" {
			rejectedID = c.CandidateID
			break
		}
	}
	if rejectedID == "" {
		t.Fatal("未在决策追踪卡中找到被拒候选")
	}
	if _, err := sc.ForceApproveCandidate(context.Background(), subID, rejectedID); err != nil {
		t.Fatalf("一键强制放行失败: %v", err)
	}

	// 升级 5：6h 0 进度死种自动清理 + 拉黑 downloadfailure + 顺位换源
	disp.active = []StalledDownloadItem{
		{Downloader: "qb", DownloadHash: "hash_ep1_v1", Title: "Dead Torrent", Progress: 0, AddedAt: now.Add(-7 * time.Hour)},
	}
	reaped, err := sc.ReapStalledDownloads(context.Background())
	if err != nil || len(reaped) != 1 || reaped[0] != "hash_ep1_v1" {
		t.Fatalf("6h 0 进度死种清理异常: reaped=%v err=%v", reaped, err)
	}
	// 死种再次出现时必须被黑名单拦截，顺位选用同轮次优健康种
	roundSwap, _ := sc.ExecuteSubscribeSearch(context.Background(), subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.2160p.WEB-DL.Dead", InfoHash: "hash_ep1_v1"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "2160p", ResourceType: "WEB-DL"},
		},
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E01.2160p.WEB-DL.Healthy", InfoHash: "hash_ep1_healthy"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep1, ResourcePix: "2160p", ResourceType: "WEB-DL"},
		},
	})
	if roundSwap.RejectedBlacklist != 1 || roundSwap.SelectedCount != 1 {
		t.Fatalf("死种拉黑后应自动顺位换源选中健康种: %+v", roundSwap)
	}

	// 升级 4 全通道回消 + 升级 3 完结转洗版待机 (State='H')
	_ = sc.HandleIngestEvent(context.Background(), TransferCompleteEventPayload{
		SubscribeID: subID,
		Season:      1,
		Episodes:    []int{1, 2, 3},
	})
	subHold, _ := repo.GetSubscribe(context.Background(), subID)
	if subHold == nil || subHold.State != SubscribeStateHold || subHold.LackEpisode != 0 {
		t.Fatalf("集齐后开启 HoldForBestVersion 应切入洗版待机态 'H'，实际: %+v", subHold)
	}

	// 升级 3：全季包折叠——同轮同时出现全季 REMUX 包与单集 E02，必须折叠单集只下全季包
	_ = sc.HandleTransferFailed(context.Background(), TransferFailedEventPayload{
		SubscribeID:  subID,
		Season:       1,
		Episodes:     []int{2, 3},
		DownloadHash: "hash_failed_23",
		Reason:       "文件校验损坏",
	})
	subRevoked, _ := repo.GetSubscribe(context.Background(), subID)
	if subRevoked.LackEpisode != 2 || subRevoked.State != SubscribeStateRunning {
		t.Fatalf("TransferFailed 应撤回完成集并恢复运行态: %+v", subRevoked)
	}
	roundPack, _ := sc.ExecuteSubscribeSearch(context.Background(), subID, "manual", []indexer.SearchResultItem{
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01.Complete.2160p.UHD.BluRay.REMUX", InfoHash: "hash_full_pack"},
			Parsed:  &domain.ParsedMedia{ResourcePix: "2160p", ResourceType: "REMUX", DVProfile: "DVP8"},
		},
		{
			Torrent: domain.TorrentInfo{Title: "Frieren.S01E02.2160p.WEB-DL", InfoHash: "hash_single_e02"},
			Parsed:  &domain.ParsedMedia{BeginEpisode: &ep2, ResourcePix: "2160p", ResourceType: "WEB-DL"},
		},
	})
	if !roundPack.SeasonPackUsed || roundPack.SelectedCount != 1 || roundPack.FoldedBySeasonPack != 1 {
		t.Fatalf("全季包应折叠抑制同轮零散单集重复下载: %+v", roundPack)
	}
}

func TestSubscribeRSSPushDormantCalendarDecisionCapAndConcurrentTransfer(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	repo := newMockSubRepo()
	disp := &mockDispatcher{}
	metaGW := &mockMetadataGW{
		airDates: []EpisodeAirDate{
			{SeasonNumber: 1, EpisodeNumber: 1, Name: "序幕", AirDate: "2026-12-11"},
			{SeasonNumber: 1, EpisodeNumber: 2, Name: "第二章", AirDate: "2026-12-12"},
			{SeasonNumber: 1, EpisodeNumber: 3, Name: "远期集", AirDate: "2026-12-25"},
		},
	}
	sc := NewSubscribeChain(SubscribeChainDeps{
		Repo:       repo,
		Dispatcher: disp,
		MediaChain: NewMediaChain(nil, metaGW),
		Filter:     &mockScoringFilter{},
		NowFunc:    func() time.Time { return now },
	})

	subID, err := sc.AddSubscribe(context.Background(), &SubscribeRecord{
		Name:         "未开播新番",
		Type:         domain.MediaTypeTV,
		TMDBID:       999001,
		Season:       1,
		TotalEpisode: 3,
		StartEpisode: 1,
		VersionMode:  "all",
		VersionRules: []VersionRule{
			{VersionID: "v4k", Name: "4K"},
			{VersionID: "v1080", Name: "1080p"},
		},
	}, true, false)
	if err != nil {
		t.Fatal(err)
	}

	// 播出日历（纯展示）：返回未来 7 天内的真实分集（连更两天均出现，第 3 集 +15 天不展示）
	subSnap, _ := repo.GetSubscribe(context.Background(), subID)
	sched := sc.BuildBroadcastSchedule(context.Background(), subSnap, 7)
	if len(sched) != 2 || sched[0].Episode != 1 || sched[0].Name != "序幕" || sched[1].Episode != 2 || sched[1].Date != "2026-12-12" {
		t.Fatalf("7 天真实排期展开异常: %+v", sched)
	}

	// 定时补搜（trigger="schedule"）：绝不因日历休眠拦截，正常记录决策轮次
	roundSched, err := sc.ExecuteSubscribeSearch(context.Background(), subID, "schedule", nil)
	if err != nil || roundSched.SkipReason != "" {
		t.Fatalf("定时补搜不应被日历休眠拦截: %+v err=%v", roundSched, err)
	}

	// Trigger B：RSS 增量直推——相同指纹第二次推送必须去重不重复处理
	rssTor := domain.TorrentInfo{
		Title:    "未开播新番 S01E01 2160p WEB-DL",
		InfoHash: "rsshash0001",
		SiteName: "Mikan",
	}
	n1, err := sc.ProcessRSSBatch(context.Background(), []domain.TorrentInfo{rssTor})
	if err != nil || n1 != 1 {
		t.Fatalf("首次 RSS 增量直推期望命中 1 个下载，实际 %d err=%v", n1, err)
	}
	n2, err := sc.ProcessRSSBatch(context.Background(), []domain.TorrentInfo{rssTor})
	if err != nil || n2 != 0 {
		t.Fatalf("重复 RSS 指纹应被增量去重过滤，实际 %d err=%v", n2, err)
	}

	// 验证 decision_summary 严格滚动保留最多 20 轮
	for i := 0; i < 25; i++ {
		_, _ = sc.ExecuteSubscribeSearch(context.Background(), subID, "schedule", nil)
	}
	subCapped, _ := repo.GetSubscribe(context.Background(), subID)
	if len(subCapped.DecisionSummary.Rounds) != MaxDecisionRounds {
		t.Fatalf("decision_summary 应滚动保留 %d 轮，实际 %d", MaxDecisionRounds, len(subCapped.DecisionSummary.Rounds))
	}

	// 验证多版本入库回消写入对应 version_progress
	_ = sc.HandleIngestEvent(context.Background(), TransferCompleteEventPayload{
		SubscribeID: subID,
		Season:      1,
		Episodes:    []int{1},
		VersionID:   "v4k",
	})
	subMulti, _ := repo.GetSubscribe(context.Background(), subID)
	if len(subMulti.VersionProgress["v4k"].CompletedEpisodes) != 1 {
		t.Fatalf("多版本独立进度未记录: %+v", subMulti.VersionProgress)
	}

}

func TestAppendDecisionRoundCapsCandidates(t *testing.T) {
	sub := &SubscribeRecord{ID: 99, Name: "压测剧集"}
	cands := make([]CandidateDecisionRecord, 0, 260)
	for i := 0; i < 250; i++ {
		cands = append(cands, CandidateDecisionRecord{
			CandidateID:     fmt.Sprintf("rej-%d", i),
			Title:           fmt.Sprintf("Low Score %d", i),
			Outcome:         "rejected_l1",
			EncodedPriority: i,
		})
	}
	cands = append(cands, CandidateDecisionRecord{
		CandidateID:     "sel-1",
		Title:           "Selected Best",
		Outcome:         "selected",
		EncodedPriority: 10,
	})
	cands = append(cands, CandidateDecisionRecord{
		CandidateID:     "forced-1",
		Title:           "Forced Pick",
		Outcome:         "forced",
		EncodedPriority: 5,
	})

	appendDecisionRound(sub, DecisionRoundSummary{
		RoundID:         "r1",
		TotalFound:      252,
		SelectedCount:   1,
		RejectedL1Count: 250,
		Candidates:      cands,
	})

	if sub.DecisionSummary == nil || len(sub.DecisionSummary.Rounds) != 1 {
		t.Fatalf("期望保存 1 轮决策记录")
	}
	got := sub.DecisionSummary.Rounds[0].Candidates
	if len(got) != MaxDecisionCandidatesPerRound {
		t.Fatalf("期望裁剪至 %d 条，实际 %d", MaxDecisionCandidatesPerRound, len(got))
	}
	hasSel, hasForced, hasTopRej := false, false, false
	for _, c := range got {
		if c.CandidateID == "sel-1" {
			hasSel = true
		}
		if c.CandidateID == "forced-1" {
			hasForced = true
		}
		if c.CandidateID == "rej-249" {
			hasTopRej = true
		}
	}
	if !hasSel || !hasForced || !hasTopRej {
		t.Fatalf("应优先保留 selected/forced 与最高优先级被拒候选: sel=%v forced=%v topRej=%v", hasSel, hasForced, hasTopRej)
	}
}

func TestTransferRecordHistoryMovieSkipsE00AndCapturesCategorySize(t *testing.T) {
	ctx := context.Background()
	tmpDir := t.TempDir()
	srcFile := filepath.Join(tmpDir, "Your.Name.2016.mkv")
	if err := os.WriteFile(srcFile, make([]byte, 2048), 0o600); err != nil {
		t.Fatalf("写入测试源文件失败: %v", err)
	}

	histStore := &mockHistoryStore{}
	tc := NewTransferChain(TransferChainDeps{
		HistoryStore: histStore,
	})

	task := TransferTask{
		SrcStorage:  "local",
		SrcPath:     srcFile,
		DestStorage: "local",
		Mode:        TransferModeLocalLink,
		Season:      0,
		Episodes:    []int{0}, // 电影订阅回消传入的占位 0 绝不能写入 E00
		Media: &domain.MediaInfo{
			Type:       domain.MediaTypeMovie,
			Category:   "动画电影",
			Title:      "你的名字。",
			Year:       "2016",
			TMDBID:     372058,
			PosterPath: "https://image.tmdb.org/t/p/w500/q719jXXEzOoYaps6babgKnONONX.jpg",
		},
	}

	if _, err := tc.recordHistory(ctx, task, filepath.Join(tmpDir, "dest.mkv"), "local", true, ""); err != nil {
		t.Fatalf("recordHistory 失败: %v", err)
	}
	if len(histStore.records) != 1 {
		t.Fatalf("期望写入 1 条历史，实际 %d", len(histStore.records))
	}
	rec := histStore.records[0]
	if rec.Episodes != "" || rec.Seasons != "" {
		t.Fatalf("电影历史记录不应包含季集占位符，实际 seasons=%q episodes=%q", rec.Seasons, rec.Episodes)
	}
	if rec.Category != "动画电影" {
		t.Fatalf("期望 category=动画电影，实际 %q", rec.Category)
	}
	if rec.Image == "" {
		t.Fatalf("期望写入海报 image")
	}
	if gotSize, _ := rec.SrcFileItem["size"].(int64); gotSize != 2048 {
		t.Fatalf("期望 src_fileitem.size=2048，实际 %+v", rec.SrcFileItem)
	}
}
