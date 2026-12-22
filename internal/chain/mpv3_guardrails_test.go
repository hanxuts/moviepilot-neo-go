package chain

import (
	"testing"
)

func TestMPv3Guardrail_RSSSubtitleAliasSegmentsTruncatedAndSingleASCII(t *testing.T) {
	// 1. 截断尾段剥离
	segs1 := extractSubtitleTitleAliasSegments("正常中文片名 / 约瑟芬·..")
	if len(segs1) != 1 || segs1[0] != "正常中文片名" {
		t.Fatalf("截断副标题尾段应剥离，实际 %v", segs1)
	}
	if segsEmpty := extractSubtitleTitleAliasSegments("被截断的单独一段…"); len(segsEmpty) != 0 {
		t.Fatalf("整段截断副标题应丢弃，实际 %v", segsEmpty)
	}

	// 2. 单字纯 ASCII 英文词不放行，多词英文片名与中文别名正常放行
	segs2 := extractSubtitleTitleAliasSegments("黑袍纠察队 / Signal! / Monster / Breaking Bad")
	for _, s := range segs2 {
		if s == "signal" || s == "monster" {
			t.Fatalf("单字纯英文副标题碎片不应进入 RSS 副标题别名，实际 %v", segs2)
		}
	}
	wantFound := map[string]bool{"黑袍纠察队": false, "breakingbad": false}
	for _, s := range segs2 {
		if _, ok := wantFound[s]; ok {
			wantFound[s] = true
		}
	}
	for k, ok := range wantFound {
		if !ok {
			t.Fatalf("期望保留副标题别名 %q，实际 %v", k, segs2)
		}
	}
}
