package indexer

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/internal/domain"
)

func TestParseNexusPHPUnreadMessagesHTML_FiltersReadRows(t *testing.T) {
	rawHTML := `
	<html><body>
	<table>
	  <tr><th>状态</th><th>标题</th><th>发件人</th><th>时间</th></tr>
	  <tr>
	    <td><img class="unreadpm" src="pic/trans.gif" alt="Unread" title="未读" /></td>
	    <td><a href="messages.php?action=viewmessage&amp;id=1001&amp;passkey=secret123"><b>H&amp;R 警告通知</b></a></td>
	    <td><a href="userdetails.php?id=0">系统</a></td>
	    <td><span title="2026-12-18 19:30:00">10分钟前</span></td>
	  </tr>
	  <tr>
	    <td><img class="readpm" src="pic/trans.gif" alt="Read" title="已读" /></td>
	    <td><a href="messages.php?action=viewmessage&amp;id=1000">旧的已读欢迎信</a></td>
	    <td><a href="userdetails.php?id=0">系统</a></td>
	    <td><span title="2026-10-01 08:00:00">2个月前</span></td>
	  </tr>
	</table>
	</body></html>`

	msgs := ParseNexusPHPUnreadMessagesHTML([]byte(rawHTML), "https://demo.example.org", "demo.example.org", "示例站", false)
	if len(msgs) != 1 {
		t.Fatalf("应仅提取 1 条未读站内信，实际 %d: %+v", len(msgs), msgs)
	}
	if msgs[0].ID != "1001" {
		t.Fatalf("ID 应为 1001，实际 %q", msgs[0].ID)
	}
	if msgs[0].Title != "H&R 警告通知" {
		t.Fatalf("标题解析异常: %q", msgs[0].Title)
	}
	if msgs[0].Sender != "系统" {
		t.Fatalf("发件人解析异常: %q", msgs[0].Sender)
	}
	if msgs[0].Time != "2026-12-18 19:30:00" {
		t.Fatalf("时间解析异常: %q", msgs[0].Time)
	}
	if strings.Contains(msgs[0].URL, "secret123") {
		t.Fatalf("URL 未脱敏 passkey: %q", msgs[0].URL)
	}
}

func TestFetchUnreadMessagesAndDetail_NexusPHPAndSSRFGuard(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmailbox":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`
				<table>
					<tr>
						<td><img class="unreadpm" title="未读" /></td>
						<td><a href="messages.php?action=viewmessage&amp;id=2026"><b>考核提醒</b></a></td>
						<td>系统</td>
						<td>2026-12-18 20:00:00</td>
					</tr>
				</table>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmessage":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`
				<html><body>
				<table><tr><td class="text">请在 [b]7天内[/b] 完成做种考核。<br/>详情访问 https://demo.example.org/test?token=mysecret&amp;a=1</td></tr></table>
				<form><textarea>回复框内容不应被提取</textarea></form>
				</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := NewUserDataEngine(srv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Schema: "NexusPhp",
		},
		Runtime: RuntimeSiteConfig{
			Name:   "测试站",
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Cookie: "c_secure_uid=123",
		},
	}

	res, err := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchUnreadMessages 失败: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != "2026" {
		t.Fatalf("未读列表结果异常: %+v", res)
	}

	detail, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, res.Messages[0])
	if err != nil {
		t.Fatalf("FetchMessageDetail 失败: %v", err)
	}
	if !strings.Contains(detail, "请在 7天内 完成做种考核") {
		t.Fatalf("正文未正确剥离 BBCode: %q", detail)
	}
	if strings.Contains(detail, "mysecret") {
		t.Fatalf("正文未脱敏 token: %q", detail)
	}
	if strings.Contains(detail, "回复框内容") {
		t.Fatalf("正文不应混入回复表单: %q", detail)
	}

	// 同源护栏验证：跨站详情 URL 必须被拒绝
	badMsg := res.Messages[0]
	badMsg.URL = "https://evil.invalid/messages.php?action=viewmessage&id=1"
	if _, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, badMsg); err == nil {
		t.Fatalf("跨站详情链接应被同源护栏拒绝")
	}
}

func TestFetchUnreadMessages_MTeamJSONAndAuthFail(t *testing.T) {
	var mode string // "", "msg_denied_profile_ok", "all_auth_fail"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/member/profile":
			if mode == "all_auth_fail" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"code": "0", "data": map[string]any{"id": "1"}})
			return
		case "/api/msg/search":
			if mode == "msg_denied_profile_ok" {
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "data": nil, "message": "Access Denied"})
				return
			}
			if mode == "all_auth_fail" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
		default:
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": "0",
			"data": map[string]any{
				"data": []map[string]any{
					{
						"id":          "901",
						"title":       "魔力奖励发放",
						"context":     "恭喜获得 [b]500[/b] 魔力",
						"createdDate": "2026-12-18 19:50:00",
						"sender":      "0",
						"unread":      true,
					},
					{
						"id":     "900",
						"title":  "已读历史消息",
						"unread": false,
					},
				},
			},
		})
	}))
	defer srv.Close()

	eng := NewUserDataEngine(srv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "m-team.example",
			URL:    srv.URL,
			APIURL: srv.URL + "/api",
			Schema: "MTorrent",
		},
		Runtime: RuntimeSiteConfig{
			Name:   "MTeam测试",
			Domain: "m-team.example",
			URL:    srv.URL,
			APIKey: "fake-api-key",
		},
	}

	res, err := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("M-Team FetchUnreadMessages 失败: %v", err)
	}
	if len(res.Messages) != 1 || res.Messages[0].ID != "901" || res.Messages[0].Sender != "系统" {
		t.Fatalf("M-Team 解析结果异常: %+v", res.Messages)
	}
	if !strings.Contains(res.Messages[0].Content, "500 魔力") {
		t.Fatalf("M-Team 正文提取异常: %q", res.Messages[0].Content)
	}

	// API Key 有效但无 /msg/search 权限：应标 Unsupported，绝不触发 AuthFailed 误熔断
	mode = "msg_denied_profile_ok"
	resDenied, errDenied := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if errDenied != nil || resDenied == nil || !resDenied.Unsupported || resDenied.AuthFailed {
		t.Fatalf("M-Team API Key 正常但无站内信权限应跳过而非报 AuthFailed: res=%+v err=%v", resDenied, errDenied)
	}

	// profile 与 msg 均返回 401：真正凭据失效
	mode = "all_auth_fail"
	res2, err2 := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err2 == nil || res2 == nil || !res2.AuthFailed {
		t.Fatalf("HTTP 401 应返回 AuthFailed=true，实际 res=%+v err=%v", res2, err2)
	}
}

func TestUserDataParser_InboxTotalVsUnreadCount(t *testing.T) {
	eng := NewUserDataEngine(nil)
	zeroHTML := `<div id="info_block"><a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (无新短讯)" /></a> 41 (0 新)</div>`
	ud0, err := eng.ParsePayload("NexusPhp", []byte(zeroHTML), nil)
	if err != nil || ud0.MessageUnread != 0 {
		t.Fatalf("41 (0 新) 不应将总短讯 41 误判为未读，实际 %d err=%v", ud0.MessageUnread, err)
	}

	threeHTML := `<div id="info_block"><a href="messages.php"><img class="inbox" alt="inbox" title="收件箱 (有新短讯)" /></a> 41 (3 新)</div>`
	ud3, err := eng.ParsePayload("NexusPhp", []byte(threeHTML), nil)
	if err != nil || ud3.MessageUnread != 3 {
		t.Fatalf("41 (3 新) 应精准解析为 3 条未读，实际 %d err=%v", ud3.MessageUnread, err)
	}
}

type captureEventPub struct {
	mu     sync.Mutex
	events []domain.EventType
}

func (c *captureEventPub) Publish(_ context.Context, ev domain.EventType, _ any) {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
}

func (c *captureEventPub) DispatchChain(_ context.Context, ev domain.EventType, payload any) (*domain.ChainEvent, error) {
	return &domain.ChainEvent{Event: domain.Event{Type: ev, Payload: payload}}, nil
}

func TestSentinel_PublishesRecoveredOnlyAfterAlerted(t *testing.T) {
	pub := &captureEventPub{}
	s := NewSiteHealthSentinel(pub)

	// 从未触发告警时 RecordSuccess 不发布恢复事件
	s.RecordSuccess("healthy.example.org")
	if len(pub.events) != 0 {
		t.Fatalf("健康站点 RecordSuccess 不应发事件，实际 %v", pub.events)
	}

	// 触发鉴权熔断告警 -> 再恢复应依次产生 tripped + recovered
	s.RecordFailure(context.Background(), "broken.example.org", "HTTP 403", true)
	s.RecordSuccess("broken.example.org")
	if len(pub.events) != 2 || pub.events[0] != domain.EventSiteHealthTripped || pub.events[1] != domain.EventSiteHealthRecovered {
		t.Fatalf("事件序列不符预期: %v", pub.events)
	}
}

const sampleNexusPHPPageHeader = `
<table class="head" width="980" cellspacing="0" cellpadding="0" align="center">
  <tr><td class="clear"><div class="logo">TestSite</div></td></tr>
</table>
<table class="mainouter" width="980" cellspacing="0" cellpadding="5" align="center">
  <tr>
    <td id="nav_block" class="text" align="center">
      <table class="main" width="940" border="0" cellspacing="0" cellpadding="0">
        <tr>
          <td class="embedded">
            <ul id="mainmenu" class="menu">
              <li class="selected"><a href="index.php">&nbsp;首&nbsp;&nbsp;页&nbsp;</a></li>
              <li><a href="forums.php">&nbsp;论&nbsp;&nbsp;坛&nbsp;</a></li>
              <li><a href="torrents.php">&nbsp;种&nbsp;&nbsp;子&nbsp;</a></li>
              <li><a href="offers.php">&nbsp;候&nbsp;&nbsp;选&nbsp;</a></li>
              <li><a href="upload.php">&nbsp;发&nbsp;&nbsp;布&nbsp;</a></li>
              <li><a href="subtitles.php">&nbsp;字&nbsp;&nbsp;幕&nbsp;</a></li>
              <li><a href="usercp.php">&nbsp;控制面板&nbsp;</a></li>
              <li><a href="users.php">&nbsp;会&nbsp;&nbsp;员&nbsp;</a></li>
              <li><a href="topten.php">&nbsp;排行榜&nbsp;</a></li>
              <li><a href="log.php">&nbsp;日&nbsp;&nbsp;志&nbsp;</a></li>
              <li><a href="chat.php">&nbsp;聊&nbsp;&nbsp;天&nbsp;</a></li>
              <li><a href="rules.php">&nbsp;规&nbsp;&nbsp;则&nbsp;</a></li>
              <li><a href="faq.php">&nbsp;常见问题&nbsp;</a></li>
              <li><a href="staff.php">&nbsp;管理组&nbsp;</a></li>
            </ul>
          </td>
        </tr>
      </table>
    </td>
  </tr>
  <tr>
    <td id="outer" class="outer" align="center">
      <table id="info_block" width="100%">
        <tr>
          <td class="bottom">欢迎回来，TestUser [退出] 分享率: 3.14 上传量: 2.5 TB 下载量: 800 GB 魔力值: 12000 <a href="messages.php">收件箱 (1 新)</a></td>
        </tr>
      </table>
`

const sampleNexusPHPPageFooter = `
    </td>
  </tr>
</table>
<div id="footer" align="center">Copyright &copy; 2026 TestSite. All Rights Reserved. Powered by NexusPHP.</div>
`

func assertNoNavPollution(t *testing.T, got string) {
	t.Helper()
	for _, navWord := range []string{"控制面板", "排行榜", "常见问题", "管理组", "欢迎回来", "Powered by"} {
		if strings.Contains(got, navWord) {
			t.Fatalf("正文被页面导航/头部/页脚噪声污染（命中 %q）: %q", navWord, got)
		}
	}
}

func TestExtractNexusPHPMessageDetail_ClassicTdTextInsideFormWithNavBlock(t *testing.T) {
	// 复现真实线上故障：顶部导航栏自身带 <td id="nav_block" class="text"> 且比短正文更长，同时真正正文包在 <form> 内
	htmlPage := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
      <form method="post" action="messages.php">
        <table class="main" width="737" border="0" cellspacing="0" cellpadding="0">
          <tr><td class="embedded">
            <h1>收件箱 - 查看短讯</h1>
            <table width="100%" border="1" cellspacing="0" cellpadding="10">
              <tr>
                <td class="colhead" colspan="2"><b>魔力发放通知</b> (由 <a href="userdetails.php?id=0">系统</a> 于 2026-12-18 20:00:00 发送)</td>
              </tr>
              <tr>
                <td class="text" colspan="2">恭喜您获得 200 魔力值奖励。</td>
              </tr>
              <tr>
                <td colspan="2" align="right">
                  <input type="submit" value="回复" />
                  <input type="submit" value="删除" />
                </td>
              </tr>
            </table>
          </td></tr>
        </table>
      </form>
      <form method="post" action="messages.php?action=takemessage">
        <textarea name="msg">快速回复草稿不应被提取</textarea>
        <input type="submit" value="发送回复" />
      </form>
` + sampleNexusPHPPageFooter + `</body></html>`

	got := ExtractNexusPHPMessageDetail([]byte(htmlPage))
	if got != "恭喜您获得 200 魔力值奖励。" {
		t.Fatalf("经典 NexusPHP 短正文提取不符预期，实际: %q", got)
	}
	assertNoNavPollution(t, got)
	if strings.Contains(got, "快速回复草稿") {
		t.Fatalf("不应混入快速回复表单文本: %q", got)
	}
}

func TestExtractNexusPHPMessageDetail_RowFollowAndModernDivVariants(t *testing.T) {
	t.Run("无td.text_键值行rowhead与rowfollow", func(t *testing.T) {
		htmlPage := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
        <table class="main" width="737">
          <tr><td class="embedded">
            <table width="100%" border="1" cellpadding="8">
              <tr><td class="rowhead">发件人</td><td class="rowfollow"><a href="userdetails.php?id=0">系统</a></td></tr>
              <tr><td class="rowhead">主题</td><td class="rowfollow">新手考核提醒</td></tr>
              <tr><td class="rowhead">时间</td><td class="rowfollow">2026-12-18 21:00:00</td></tr>
              <tr><td class="rowhead">内容</td><td class="rowfollow">请在本月底前完成做种时长与上传量指标，避免账号受限。</td></tr>
              <tr><td colspan="2" align="right"><a href="messages.php?action=reply&amp;id=101">回复</a> | <a href="messages.php?action=deletemessage&amp;id=101">删除</a></td></tr>
            </table>
          </td></tr>
        </table>
` + sampleNexusPHPPageFooter + `</body></html>`

		got := ExtractNexusPHPMessageDetail([]byte(htmlPage))
		if got != "请在本月底前完成做种时长与上传量指标，避免账号受限。" {
			t.Fatalf("rowhead+rowfollow 变体正文提取异常: %q", got)
		}
		assertNoNavPollution(t, got)
	})

	t.Run("无td.text_colhead紧跟rowfollow与底部操作栏", func(t *testing.T) {
		htmlPage := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
        <table class="main" width="737">
          <tr><td class="embedded">
            <table width="100%" border="1" cellpadding="8">
              <tr><td class="colhead" colspan="2"><b>做种奖励</b> (由 系统 于 2026-12-18 21:30:00 发送)</td></tr>
              <tr><td class="rowfollow" colspan="2">您本周连续保种 7 天，系统已发放额外魔力奖励。</td></tr>
              <tr><td class="rowfollow" colspan="2" align="right"><a href="messages.php?action=reply&amp;id=102">回复</a> | <a href="messages.php?action=deletemessage&amp;id=102">删除</a> | <a href="messages.php">返回收件箱</a></td></tr>
            </table>
          </td></tr>
        </table>
` + sampleNexusPHPPageFooter + `</body></html>`

		got := ExtractNexusPHPMessageDetail([]byte(htmlPage))
		if got != "您本周连续保种 7 天，系统已发放额外魔力奖励。" {
			t.Fatalf("colhead+rowfollow 变体正文提取异常: %q", got)
		}
		assertNoNavPollution(t, got)
	})

	t.Run("现代Bootstrap主题_div.card-body与div.message-content含嵌套div", func(t *testing.T) {
		cardHTML := `<!DOCTYPE html><html><body>
		<header>
		  <nav class="navbar">
		    <a href="index.php">首页</a> <a href="forums.php">论坛</a> <a href="torrents.php">种子</a>
		    <a href="offers.php">候选</a> <a href="upload.php">发布</a> <a href="subtitles.php">字幕</a>
		    <a href="usercp.php">控制面板</a> <a href="topten.php">排行榜</a> <a href="rules.php">规则</a>
		  </nav>
		</header>
		<main class="container">
		  <div class="card">
		    <div class="card-header"><h5>活动通知</h5><span>发件人：系统</span> <span>2026-12-18 22:00:00</span></div>
		    <div class="card-body">
		      <p>全站免费活动已开启，持续 48 小时。</p>
		      <p>请注意合理安排下载带宽。</p>
		    </div>
		    <div class="card-footer"><a href="messages.php?action=reply&amp;id=103">回复</a></div>
		  </div>
		</main>
		<footer>Copyright &copy; 2026 TestSite</footer>
		</body></html>`

		gotCard := ExtractNexusPHPMessageDetail([]byte(cardHTML))
		if !strings.Contains(gotCard, "全站免费活动已开启，持续 48 小时。") || !strings.Contains(gotCard, "请注意合理安排下载带宽。") {
			t.Fatalf("card-body 主题正文提取异常: %q", gotCard)
		}
		assertNoNavPollution(t, gotCard)

		nestedDivHTML := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
        <div class="message-content">
          <div class="quote-box">引用：原始工单编号 #2026</div>
          <div class="reply-text">管理员已处理您的申诉并恢复下载权限。</div>
        </div>
` + sampleNexusPHPPageFooter + `</body></html>`

		gotNested := ExtractNexusPHPMessageDetail([]byte(nestedDivHTML))
		if !strings.Contains(gotNested, "引用：原始工单编号 #2026") || !strings.Contains(gotNested, "管理员已处理您的申诉并恢复下载权限。") {
			t.Fatalf("嵌套 div.message-content 不应提前截断，实际: %q", gotNested)
		}
		assertNoNavPollution(t, gotNested)
	})
}

func TestExtractNexusPHPMessageDetail_MultilineQuoteLinksAndAngleBrackets(t *testing.T) {
	htmlPage := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
      <table class="main" width="737">
        <tr><td class="embedded">
          <table width="100%" border="1" cellpadding="10">
            <tr><td class="colhead" colspan="2"><b>做种规范提示</b> (由 <a href="userdetails.php?id=0">系统</a> 于 2026-12-18 22:30:00 发送)</td></tr>
            <tr>
              <td class="text" colspan="2">
                <p>您好，您下载的 <a href="details.php?id=888&amp;passkey=topsecret">&lt;测试影片 2026&gt;</a> 尚未满足最低保种时长。</p>
                <fieldset><legend>引用提醒</legend>单种需连续做种满 72 小时，否则将记一次警告。</fieldset>
                <p>详情请查阅 <a href="rules.php">站点规则</a> 与 <a href="faq.php">常见问题</a>，链接 https://example.com/hr?token=leak123&amp;id=888 。</p>
              </td>
            </tr>
          </table>
        </td></tr>
      </table>
` + sampleNexusPHPPageFooter + `</body></html>`

	got := ExtractNexusPHPMessageDetail([]byte(htmlPage))
	for _, navWord := range []string{"控制面板", "排行榜", "管理组", "欢迎回来", "Powered by"} {
		if strings.Contains(got, navWord) {
			t.Fatalf("正文被页面导航/头部/页脚噪声污染（命中 %q）: %q", navWord, got)
		}
	}
	for _, want := range []string{
		"您好，您下载的 <测试影片 2026> 尚未满足最低保种时长。",
		"引用提醒",
		"单种需连续做种满 72 小时，否则将记一次警告。",
		"详情请查阅 站点规则 与 常见问题",
		"token=***",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("正文缺少预期片段 %q，实际: %q", want, got)
		}
	}
	if strings.Contains(got, "leak123") || strings.Contains(got, "topsecret") {
		t.Fatalf("敏感参数未脱敏: %q", got)
	}
	if !strings.Contains(got, "\n") {
		t.Fatalf("多段正文应保留清晰换行: %q", got)
	}
}

func TestExtractNexusPHPMessageDetail_LoginEmptyAndBareNavFallbackSafety(t *testing.T) {
	t.Run("登录页含导航栏时必须安全返回空", func(t *testing.T) {
		loginHTML := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
        <form method="post" action="takelogin.php">
          <table>
            <tr><td class="text">请登录 TestSite 继续访问</td></tr>
            <tr><td><input type="text" name="username" /><input type="password" name="password" /></td></tr>
          </table>
        </form>
` + sampleNexusPHPPageFooter + `</body></html>`

		if got := ExtractNexusPHPMessageDetail([]byte(loginHTML)); got != "" {
			t.Fatalf("登录页应安全返回空正文，实际: %q", got)
		}
	})

	t.Run("无正文容器仅有导航栏与页脚时绝不输出导航文本", func(t *testing.T) {
		noBodyHTML := `<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
        <div class="notice">未找到该消息或已过期。</div>
` + sampleNexusPHPPageFooter + `</body></html>`

		if got := ExtractNexusPHPMessageDetail([]byte(noBodyHTML)); got != "" {
			t.Fatalf("无正文容器页面应安全返回空正文，绝不抓取导航栏，实际: %q", got)
		}
	})

	t.Run("极端无ID和Class标记的裸导航表格也必须被拦截", func(t *testing.T) {
		bareNavHTML := `<!DOCTYPE html><html><body>
        <table>
          <tr>
            <td class="text">
              <a href="index.php">首 页</a> / <a href="forums.php">论坛</a> / <a href="torrents.php">种子</a> /
              <a href="offers.php">候选</a> / <a href="upload.php">发布</a> / <a href="subtitles.php">字幕</a> /
              <a href="usercp.php">控制面板</a> / <a href="users.php">会员</a> / <a href="topten.php">排行榜</a> /
              <a href="log.php">日志</a> / <a href="chat.php">聊天</a> / <a href="rules.php">规则</a> /
              <a href="faq.php">常见问题</a> / <a href="staff.php">管理组</a>
            </td>
          </tr>
        </table>
        </body></html>`

		if got := ExtractNexusPHPMessageDetail([]byte(bareNavHTML)); got != "" {
			t.Fatalf("无 ID/Class 裸导航表应被导航特征护栏拦截返回空，实际: %q", got)
		}
	})
}

func TestParseAndFetchNexusPHPMessage_NestedOuterTableAmpAndRelativeQueryURL(t *testing.T) {
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.RequestURI())
		switch {
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmailbox":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
              <form method="post" action="messages.php">
                <table width="100%" border="1">
                  <tr>
                    <td><img class="unreadpm" title="未读" /></td>
                    <td><a href="messages.php?action=viewmessage&amp;id=1001"><b>实体转义链接测试</b></a></td>
                    <td><a href="userdetails.php?id=0">系统</a></td>
                    <td><span title="2026-12-18 19:00:00">刚刚</span></td>
                  </tr>
                  <tr>
                    <td><img class="unreadpm" title="未读" /></td>
                    <td><a href="?action=viewmessage&amp;id=1002"><b>相对查询串链接测试</b></a></td>
                    <td>系统</td>
                    <td>2026-12-18 19:05:00</td>
                  </tr>
                  <tr>
                    <td><img class="unreadpm" title="未读" /></td>
                    <td><a href="messages.php?action=viewmessage&amp;id=1003"><b>重定向首页测试</b></a></td>
                    <td>系统</td>
                    <td>2026-12-18 19:10:00</td>
                  </tr>
                </table>
              </form>
` + sampleNexusPHPPageFooter + `</body></html>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmessage" && r.URL.Query().Get("id") == "1001":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
              <table width="100%">
                <tr><td class="colhead" colspan="2"><b>实体转义链接测试</b> (由 系统 于 2026-12-18 19:00:00 发送)</td></tr>
                <tr><td class="text" colspan="2">第一条站内信真实正文。</td></tr>
              </table>
` + sampleNexusPHPPageFooter + `</body></html>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmessage" && r.URL.Query().Get("id") == "1002":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `
              <table width="100%">
                <tr><td class="colhead" colspan="2"><b>相对查询串链接测试</b> (由 系统 于 2026-12-18 19:05:00 发送)</td></tr>
                <tr><td class="rowfollow" colspan="2">第二条站内信真实正文（无 td.text）。</td></tr>
              </table>
` + sampleNexusPHPPageFooter + `</body></html>`))
		case r.URL.Path == "/messages.php" && r.URL.Query().Get("action") == "viewmessage" && r.URL.Query().Get("id") == "1003":
			http.Redirect(w, r, "/index.php", http.StatusFound)
		case r.URL.Path == "/index.php":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<!DOCTYPE html><html><body>` + sampleNexusPHPPageHeader + `<p>首页公告</p>` + sampleNexusPHPPageFooter + `</body></html>`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	eng := NewUserDataEngine(srv.Client())
	site := &ResolvedSite{
		Def: SiteDefinition{
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Schema: "NexusPhp",
		},
		Runtime: RuntimeSiteConfig{
			Name:   "TestSite",
			Domain: "127.0.0.1",
			URL:    srv.URL,
			Cookie: "c_secure_uid=100",
		},
	}

	res, err := eng.FetchUnreadMessages(context.Background(), srv.Client(), site)
	if err != nil {
		t.Fatalf("FetchUnreadMessages 失败: %v", err)
	}
	if len(res.Messages) != 3 {
		t.Fatalf("期望提取 3 条嵌套外层表格中的未读消息，实际 %d: %+v", len(res.Messages), res.Messages)
	}
	if !strings.HasSuffix(res.Messages[0].URL, "/messages.php?action=viewmessage&id=1001") {
		t.Fatalf("&amp; 详情链接解码异常: %q", res.Messages[0].URL)
	}
	if !strings.HasSuffix(res.Messages[1].URL, "/messages.php?action=viewmessage&id=1002") {
		t.Fatalf("?action=viewmessage 相对查询链接未补齐 /messages.php: %q", res.Messages[1].URL)
	}

	d1, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, res.Messages[0])
	if err != nil || d1 != "第一条站内信真实正文。" {
		t.Fatalf("消息 1001 详情提取异常: got=%q err=%v", d1, err)
	}
	d2, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, res.Messages[1])
	if err != nil || d2 != "第二条站内信真实正文（无 td.text）。" {
		t.Fatalf("消息 1002 详情提取异常: got=%q err=%v", d2, err)
	}
	d3, err := eng.FetchMessageDetail(context.Background(), srv.Client(), site, res.Messages[2])
	if err != nil || d3 != "" {
		t.Fatalf("重定向回首页时应安全返回空正文，实际 got=%q err=%v", d3, err)
	}
}

func TestGenericJSONMessages_EntityTitleRelativeURLAndAngleBrackets(t *testing.T) {
	raw := []byte(`{
		"data": [
			{
				"id": "501",
				"title": "H&amp;R 通知 &quot;重要&quot;",
				"content": "您下载的 <测试影片 2026> 请保持做种，[b]谢谢配合[/b]",
				"sender": "系统",
				"created_at": "2026-12-18 23:00:00",
				"url": "/notifications/501",
				"unread": true
			}
		]
	}`)
	msgs := parseGenericJSONMessages(raw, "example.com", "TestSite", "https://example.com/notifications")
	if len(msgs) != 1 {
		t.Fatalf("期望 1 条消息，实际 %d", len(msgs))
	}
	if msgs[0].Title != `H&R 通知 "重要"` {
		t.Fatalf("JSON 标题实体未解码: %q", msgs[0].Title)
	}
	if msgs[0].Content != "您下载的 <测试影片 2026> 请保持做种，谢谢配合" {
		t.Fatalf("纯文本尖括号不应被误删: %q", msgs[0].Content)
	}
	if msgs[0].URL != "https://example.com/notifications/501" {
		t.Fatalf("相对 URL 未正确补全: %q", msgs[0].URL)
	}
}
