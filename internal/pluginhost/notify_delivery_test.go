package pluginhost

import (
	"context"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
	"github.com/4Nest/moviepilot-neo-go/internal/notify"
	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

type stubNotifyDriver struct {
	name string
	sent []domain.NotificationMessage
}

func (s *stubNotifyDriver) Name() string { return s.name }
func (s *stubNotifyDriver) Send(_ context.Context, msg domain.NotificationMessage) (string, error) {
	s.sent = append(s.sent, msg)
	return "m-1", nil
}
func (s *stubNotifyDriver) Edit(_ context.Context, _ domain.NotificationMessage) error { return nil }

func TestDomainNotifyAdapter_ReportsZeroDeliveryAndNormalizesCategories(t *testing.T) {
	disp := notify.NewDispatcher(notify.QueueOptions{})
	drv := &stubNotifyDriver{name: "通知1"}
	disp.ReplaceAllWithMeta(
		[]notify.ChannelRegistration{{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"资源下载", "整理入库", "订阅", "站点", "媒体服务器", "手动处理", "插件", "其它"},
		}},
		nil,
	)

	adapter := DomainNotifyAdapter{Sender: disp}

	// 1. 标准 "插件" 分类正常送达
	res, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "光影年鉴",
		Text:  "年度战报正文",
	})
	if err != nil || res == nil || !res.Success || res.Delivered != 1 {
		t.Fatalf("expected plugin category delivered=1, got res=%+v err=%v", res, err)
	}

	// 2. 兼容历史 "系统通知" 归一化至 "其它" 正常送达
	resSys, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "系统通知",
		Title: "系统提醒",
		Text:  "兼容老分类",
	})
	if err != nil || resSys == nil || !resSys.Success || resSys.Delivered != 1 {
		t.Fatalf("expected 系统通知 normalized to 其它 and delivered=1, got res=%+v err=%v", resSys, err)
	}

	// 3. 当渠道关闭了 "插件" 开关且无外部通知转发插件时，绝不静默返回 Success=true
	disp.ReplaceAllWithMeta(
		[]notify.ChannelRegistration{{
			Driver:   drv,
			Type:     "telegram",
			Switches: []string{"整理入库"},
		}},
		nil,
	)
	resBlocked, err := adapter.SendMessage(context.Background(), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "被过滤的战报",
		Text:  "不应静默成功",
	})
	if err != nil {
		t.Fatalf("unexpected hard error on filtered delivery: %v", err)
	}
	if resBlocked == nil || resBlocked.Success || !strings.Contains(resBlocked.Message, "没有匹配的可发送通知渠道") {
		t.Fatalf("expected explicit Success=false when delivered=0, got res=%+v", resBlocked)
	}

	// 4. 若存在外部 notice.message 转发插件（如 WeChatForward），则允许走外部转发不误报失败
	resForwarded, err := adapter.SendMessage(withExternalNoticeForwarder(context.Background()), pluginsdk.NotifyMessageRequest{
		MType: "插件",
		Title: "外部转发战报",
		Text:  "应放行给外部转发插件",
	})
	if err != nil || resForwarded == nil || !resForwarded.Success {
		t.Fatalf("expected Success=true with external forwarder, got res=%+v err=%v", resForwarded, err)
	}
}
