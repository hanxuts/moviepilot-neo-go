package scheduler

import (
	"context"
	"testing"
	"time"
)

func TestLoop4_01_CronTriggerNextDSTTransitionsNoDeadlock(t *testing.T) {
	mustLoc := func(name string) *time.Location {
		loc, err := time.LoadLocation(name)
		if err != nil {
			t.Skipf("系统缺少 tzdata 时区 %s: %v", name, err)
		}
		return loc
	}

	ny := mustLoc("America/New_York")
	berlin := mustLoc("Europe/Berlin")
	havana := mustLoc("America/Havana")
	lordHowe := mustLoc("Australia/Lord_Howe")
	kolkata := mustLoc("Asia/Kolkata")

	cases := []struct {
		name  string
		expr  string
		loc   *time.Location
		after time.Time
		want  time.Time
	}{
		{
			name:  "纽约春季跳小时_03点任务跨越不存在的02点",
			expr:  "0 3 * * *",
			loc:   ny,
			after: time.Date(2026, 3, 8, 1, 30, 0, 0, ny),
			want:  time.Date(2026, 3, 8, 3, 0, 0, 0, ny),
		},
		{
			name:  "纽约春季跳小时_不存在的02点30分任务落至次日02点30分",
			expr:  "30 2 * * *",
			loc:   ny,
			after: time.Date(2026, 3, 8, 1, 30, 0, 0, ny),
			want:  time.Date(2026, 3, 9, 2, 30, 0, 0, ny),
		},
		{
			name:  "柏林春季跳小时_03点任务跨越不存在的02点",
			expr:  "0 3 * * *",
			loc:   berlin,
			after: time.Date(2026, 3, 29, 1, 45, 0, 0, berlin),
			want:  time.Date(2026, 3, 29, 3, 0, 0, 0, berlin),
		},
		{
			name:  "哈瓦那午夜00点跨DST跃迁不回退死循环",
			expr:  "0 1 * * *",
			loc:   havana,
			after: time.Date(2026, 3, 7, 23, 30, 0, 0, havana),
			want:  time.Date(2026, 3, 8, 1, 0, 0, 0, havana),
		},
		{
			name:  "哈瓦那午夜00点任务跳过不存在的00点落至次日",
			expr:  "0 0 * * *",
			loc:   havana,
			after: time.Date(2026, 3, 7, 23, 30, 0, 0, havana),
			want:  time.Date(2026, 3, 9, 0, 0, 0, 0, havana),
		},
		{
			name:  "豪勋爵岛半小时DST跃迁_02点30分命中",
			expr:  "30 2 * * *",
			loc:   lordHowe,
			after: time.Date(2026, 10, 4, 1, 30, 0, 0, lordHowe),
			want:  time.Date(2026, 10, 4, 2, 30, 0, 0, lordHowe),
		},
		{
			name:  "加尔各答UTC+5:30非整小时偏移精准对齐整点",
			expr:  "0 15 * * *",
			loc:   kolkata,
			after: time.Date(2026, 5, 10, 14, 23, 45, 0, kolkata),
			want:  time.Date(2026, 5, 10, 15, 0, 0, 0, kolkata),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			trig, err := ParseCron(tc.expr, tc.loc)
			if err != nil {
				t.Fatalf("ParseCron(%q) failed: %v", tc.expr, err)
			}
			done := make(chan time.Time, 1)
			go func() {
				done <- trig.Next(tc.after)
			}()
			select {
			case got := <-done:
				if got.IsZero() {
					t.Fatalf("Next 返回零值")
				}
				if !got.After(tc.after) {
					t.Fatalf("Next(%v) = %v 未严格晚于 after", tc.after, got)
				}
				if !got.Equal(tc.want) {
					t.Fatalf("Next(%v) = %v, 期望 %v", tc.after, got, tc.want)
				}
				if !trig.Matches(got) {
					t.Fatalf("Next 返回值 %v 未通过 Matches 校验", got)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatalf("CronTrigger.Next(%q) 在 DST 跃迁点卡死超时", tc.expr)
			}
		})
	}

	// 验证秋季回拨（2026-11-01 America/New_York 01:xx 出现两次）连续推进单调递增且不死循环
	t.Run("纽约秋季回拨单调前进不死循环", func(t *testing.T) {
		trig, err := ParseCron("0 1 * * *", ny)
		if err != nil {
			t.Fatalf("ParseCron failed: %v", err)
		}
		cur := time.Date(2026, 11, 1, 0, 30, 0, 0, ny)
		for i := 0; i < 4; i++ {
			nxt := trig.Next(cur)
			if nxt.IsZero() || !nxt.After(cur) {
				t.Fatalf("第 %d 步推进未单调递增: cur=%v next=%v", i, cur, nxt)
			}
			cur = nxt
		}
	})

	// 端到端验证 Scheduler 持锁操作（UpdateJobTrigger / SetJobEnabled / runLoop）在 DST 春季跳过小时不会死锁
	t.Run("Scheduler在DST春季跃迁点注册更新启停不死锁", func(t *testing.T) {
		now := time.Date(2026, 3, 8, 1, 30, 0, 0, ny)
		sched := New(Options{
			Location: ny,
			Clock:    func() time.Time { return now },
		})
		trig, err := ParseCron("0 3 * * *", ny)
		if err != nil {
			t.Fatalf("ParseCron failed: %v", err)
		}
		if err := sched.Register(JobConfig{
			ID:      "dst_spring_job",
			Name:    "DST测试任务",
			Trigger: trig,
			Fn:      func(context.Context, ProgressReporter) error { return nil },
		}); err != nil {
			t.Fatalf("Register failed: %v", err)
		}
		if !sched.SetJobEnabled("dst_spring_job", false) {
			t.Fatal("SetJobEnabled(false) 应返回 true")
		}
		if !sched.SetJobEnabled("dst_spring_job", true) {
			t.Fatal("SetJobEnabled(true) 应返回 true")
		}
		if !sched.UpdateJobTrigger("dst_spring_job", trig) {
			t.Fatal("UpdateJobTrigger 应返回 true")
		}
		if err := sched.Start(); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		stopCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := sched.Stop(stopCtx); err != nil {
			t.Fatalf("Stop failed: %v", err)
		}
	})
}
