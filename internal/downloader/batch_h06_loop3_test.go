package downloader

import (
	"bytes"
	"strings"
	"testing"
)

func TestBatchH06_Loop3_06_BencodeMaxNestingDepth(t *testing.T) {
	t.Run("深嵌套列表被上限拦截不溢出", func(t *testing.T) {
		depth := 20000
		payload := make([]byte, 0, depth*2)
		payload = append(payload, bytes.Repeat([]byte{'l'}, depth)...)
		payload = append(payload, bytes.Repeat([]byte{'e'}, depth)...)

		if _, err := BencodeDecode(payload); err == nil || !strings.Contains(err.Error(), "max nesting depth") {
			t.Fatalf("期望深嵌套列表报 max nesting depth 错误，实际 err=%v", err)
		}
	})

	t.Run("深嵌套字典被上限拦截", func(t *testing.T) {
		depth := maxBencodeDepth + 10
		var buf bytes.Buffer
		for i := 0; i < depth; i++ {
			buf.WriteString("d1:a")
		}
		buf.WriteString("i1e")
		for i := 0; i < depth; i++ {
			buf.WriteByte('e')
		}

		if _, err := BencodeDecode(buf.Bytes()); err == nil || !strings.Contains(err.Error(), "max nesting depth") {
			t.Fatalf("期望深嵌套字典报 max nesting depth 错误，实际 err=%v", err)
		}
	})

	t.Run("正常嵌套深度与合法种子正常解析", func(t *testing.T) {
		valid := []byte("d8:announce27:https://tracker.example/ann4:infod6:lengthi1024e4:name10:sample.mkv12:piece lengthi16384e6:pieces20:01234567890123456789ee")
		if _, err := ExtractRawInfoBytes(valid); err != nil {
			t.Fatalf("合法种子解析失败: %v", err)
		}
		var buf bytes.Buffer
		for i := 0; i < 16; i++ {
			buf.WriteByte('l')
		}
		buf.WriteString("i42e")
		for i := 0; i < 16; i++ {
			buf.WriteByte('e')
		}
		if _, err := BencodeDecode(buf.Bytes()); err != nil {
			t.Fatalf("16 层合法嵌套解析失败: %v", err)
		}
	})
}
