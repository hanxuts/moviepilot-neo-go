package scheduler

import (
	"fmt"
	"time"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

// 12 项内置核心定时任务唯一 ID 常量。
const (
	JobCookieCloud        = "cookiecloud"
	JobNewSubscribeSearch = "new_subscribe_search"
	JobSubscribeTMDB      = "subscribe_tmdb"
	JobWordsSync          = "words_sync"
	JobSubscribeSearch    = "subscribe_search"
	JobSubscribeRefresh   = "subscribe_refresh"
	JobTransfer           = "transfer"
	JobDirectoryMonitor   = "directory_monitor"
	JobDataCleanup        = "data_cleanup"
	JobUserAuth           = "user_auth"
	JobSiteDataRefresh    = "sitedata_refresh"
	JobSiteMessageCheck   = "site_message_check"
)

// BuiltinJobSpec 描述一项内置核心定时任务的默认规格。
type BuiltinJobSpec struct {
	ID               string
	Name             string
	Provider         string
	LogScope         string
	DefaultCron      string
	DefaultInterval  time.Duration
	InitialDelay     time.Duration
	DefaultTimeout   time.Duration
	CoalesceTriggers bool
}

// BuiltinJobSpecs 返回全部 12 项内置核心定时任务的默认定义列表。
func BuiltinJobSpecs() []BuiltinJobSpec {
	return []BuiltinJobSpec{
		{
			ID:              JobCookieCloud,
			Name:            "同步CookieCloud站点",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSearch,
			DefaultInterval: 30 * time.Minute,
			InitialDelay:    5 * time.Minute,
		},
		{
			ID:              JobNewSubscribeSearch,
			Name:            "新增订阅搜索",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSubscribe,
			DefaultInterval: 5 * time.Minute,
		},
		{
			ID:              JobSubscribeTMDB,
			Name:            "订阅元数据更新",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSubscribe,
			DefaultInterval: 6 * time.Hour,
		},
		{
			ID:              JobWordsSync,
			Name:            "词表远程同步",
			Provider:        "[系统]",
			LogScope:        domain.ScopeMetadata,
			DefaultInterval: 6 * time.Hour,
		},
		{
			ID:              JobSubscribeSearch,
			Name:            "订阅搜索补全",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSubscribe,
			DefaultInterval: 24 * time.Hour,
		},
		{
			ID:              JobSubscribeRefresh,
			Name:            "订阅刷新",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSubscribe,
			DefaultInterval: 30 * time.Minute,
		},
		{
			ID:               JobTransfer,
			Name:             "下载文件整理",
			Provider:         "[系统]",
			LogScope:         domain.ScopeTransfer,
			DefaultInterval:  5 * time.Minute,
			CoalesceTriggers: true,
		},
		{
			ID:               JobDirectoryMonitor,
			Name:             "目录监控整理",
			Provider:         "[系统]",
			LogScope:         domain.ScopeTransfer,
			DefaultInterval:  2 * time.Minute,
			CoalesceTriggers: true,
		},
		{
			ID:          JobDataCleanup,
			Name:        "数据表清理",
			Provider:    "[系统]",
			LogScope:    domain.ScopeSystem,
			DefaultCron: "30 3 * * *",
		},
		{
			ID:              JobUserAuth,
			Name:            "用户认证检查",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSystem,
			DefaultInterval: 24 * time.Hour,
			InitialDelay:    6 * time.Hour,
		},
		{
			ID:              JobSiteDataRefresh,
			Name:            "站点数据刷新",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSearch,
			DefaultInterval: 6 * time.Hour,
		},
		{
			ID:              JobSiteMessageCheck,
			Name:            "站点站内信巡检",
			Provider:        "[系统]",
			LogScope:        domain.ScopeSearch,
			DefaultInterval: 30 * time.Minute,
			InitialDelay:    3 * time.Minute,
		},
	}
}

// BuiltinOverride 允许 L4 装配层按用户系统配置覆写某项内置任务的触发器、超时或禁用状态。
type BuiltinOverride struct {
	Disabled bool
	Trigger  Trigger
	Name     string
	Timeout  time.Duration
}

// DefaultBuiltinTrigger 根据内置任务默认规格构造对应触发器，供暂停后恢复定时调度时使用。
func DefaultBuiltinTrigger(jobID string, loc *time.Location) (Trigger, bool, error) {
	if loc == nil {
		loc = time.Local
	}
	for _, spec := range BuiltinJobSpecs() {
		if spec.ID != jobID {
			continue
		}
		if spec.DefaultCron != "" {
			t, err := ParseCron(spec.DefaultCron, loc)
			return t, true, err
		}
		t, err := NewIntervalTrigger(spec.DefaultInterval, spec.InitialDelay)
		return t, true, err
	}
	return nil, false, nil
}

// RegisterBuiltins 根据 L4 传入的业务处理函数映射与可选配置覆写，批量注册全部内置核心任务。
// 仅注册 handlers 中非 nil 的任务（允许按模块渐进装配）。
func (s *Scheduler) RegisterBuiltins(handlers map[string]JobFunc, overrides map[string]BuiltinOverride) error {
	for _, spec := range BuiltinJobSpecs() {
		ov := overrides[spec.ID]
		fn := handlers[spec.ID]
		if fn == nil {
			continue
		}
		defaultTrigger := ov.Trigger
		if defaultTrigger == nil {
			var err error
			if spec.DefaultCron != "" {
				defaultTrigger, err = ParseCron(spec.DefaultCron, s.location)
			} else {
				defaultTrigger, err = NewIntervalTrigger(spec.DefaultInterval, spec.InitialDelay)
			}
			if err != nil {
				return fmt.Errorf("构建内置任务 %s 默认触发器失败: %w", spec.ID, err)
			}
		}
		var trigger Trigger
		if !ov.Disabled {
			trigger = defaultTrigger
		}
		name := spec.Name
		if ov.Name != "" {
			name = ov.Name
		}
		timeout := spec.DefaultTimeout
		if ov.Timeout != 0 {
			timeout = ov.Timeout
		}
		if err := s.Register(JobConfig{
			ID:               spec.ID,
			Name:             name,
			Provider:         spec.Provider,
			LogScope:         spec.LogScope,
			Trigger:          trigger,
			DefaultTrigger:   defaultTrigger,
			Timeout:          timeout,
			CoalesceTriggers: spec.CoalesceTriggers,
			Fn:               fn,
		}); err != nil {
			return err
		}
	}
	return nil
}
