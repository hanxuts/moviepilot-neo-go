package pluginsdk_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/4Nest/moviepilot-neo-go/pkg/pluginsdk"
)

func TestAddSubscribeRequestSkipNotifyJSON(t *testing.T) {
	// 1. 默认 SkipNotify=false 时因 omitempty 不输出 skip_notify，保持存量协议字节兼容
	defaultReq := pluginsdk.AddSubscribeRequest{
		Title:    "示例影片",
		Year:     "2025",
		Type:     "电影",
		Username: "demo-plugin",
	}
	rawDefault, err := json.Marshal(defaultReq)
	if err != nil {
		t.Fatalf("marshal default AddSubscribeRequest: %v", err)
	}
	if strings.Contains(string(rawDefault), "skip_notify") {
		t.Fatalf("默认 SkipNotify=false 不应序列化 skip_notify 字段，实际=%s", string(rawDefault))
	}

	var decodedDefault pluginsdk.AddSubscribeRequest
	if err := json.Unmarshal(rawDefault, &decodedDefault); err != nil {
		t.Fatalf("unmarshal default AddSubscribeRequest: %v", err)
	}
	if decodedDefault.SkipNotify {
		t.Fatalf("缺省 skip_notify 反序列化应为 false")
	}

	// 2. SkipNotify=true 双向序列化与反序列化保持一致
	silentReq := pluginsdk.AddSubscribeRequest{
		Title:         "静默测试影片",
		Year:          "2025",
		Type:          "电影",
		Username:      "demo-plugin",
		SkipIntercept: true,
		SkipNotify:    true,
	}
	rawSilent, err := json.Marshal(silentReq)
	if err != nil {
		t.Fatalf("marshal silent AddSubscribeRequest: %v", err)
	}
	if !strings.Contains(string(rawSilent), `"skip_notify":true`) {
		t.Fatalf("SkipNotify=true 应序列化为 skip_notify:true，实际=%s", string(rawSilent))
	}

	var decodedSilent pluginsdk.AddSubscribeRequest
	if err := json.Unmarshal(rawSilent, &decodedSilent); err != nil {
		t.Fatalf("unmarshal silent AddSubscribeRequest: %v", err)
	}
	if !decodedSilent.SkipNotify {
		t.Fatalf("skip_notify:true 反序列化后应为 true")
	}
	if !decodedSilent.SkipIntercept {
		t.Fatalf("skip_intercept:true 反序列化后应为 true")
	}

	// 3. 显式 skip_notify:false 向后兼容
	var decodedExplicitFalse pluginsdk.AddSubscribeRequest
	if err := json.Unmarshal([]byte(`{"title":"兼容影片","type":"电影","username":"u","skip_notify":false}`), &decodedExplicitFalse); err != nil {
		t.Fatalf("unmarshal explicit false: %v", err)
	}
	if decodedExplicitFalse.SkipNotify {
		t.Fatalf("显式 skip_notify:false 反序列化后应为 false")
	}
}
