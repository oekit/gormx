package datatypes

import "testing"

// TestJSONTypes_ScanEmptyTextFailsLoud 回归：空文本（`""` / `[]byte{}`）不是
// 合法 JSON，Scan 必须按包文档「非法 JSON 显式报错、不吞零值」的承诺返回
// error——旧实现用 `if len(b) == 0 { *s = nil; return nil }` 把坏数据静默
// 漂移成 NULL 语义的 nil，调用方无法区分「从未写入」与「列内容损坏」。
func TestJSONTypes_ScanEmptyTextFailsLoud(t *testing.T) {
	for _, src := range []any{"", []byte{}} {
		var s JSONSlice[string]
		if err := s.Scan(src); err == nil {
			t.Errorf("JSONSlice.Scan(%#v) 应显式报错（空文本不是合法 JSON），got nil（值被静默置为 %v）", src, s)
		}

		var m JSONMap[string, int]
		if err := m.Scan(src); err == nil {
			t.Errorf("JSONMap.Scan(%#v) 应显式报错（空文本不是合法 JSON），got nil（值被静默置为 %v）", src, m)
		}
	}

	// NULL（nil）仍按文档读回 nil 零值，不受本次收紧影响。
	var s JSONSlice[string] = JSONSlice[string]{"old"}
	if err := s.Scan(nil); err != nil {
		t.Fatalf("JSONSlice.Scan(nil) 应成功并置 nil，got %v", err)
	}
	if s != nil {
		t.Errorf("JSONSlice.Scan(nil) 应置 nil，got %v", s)
	}
}
