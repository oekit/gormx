package auditseal

import (
	"context"
	"strings"
	"testing"
)

// TestSealRejectsNilRowElement 回归 gormx#492：rows 含 nil 元素必须 fail-fast 返回错误，
// 不得 panic、不得已回填合法行的链字段、不得插入任何行。
func TestSealRejectsNilRowElement(t *testing.T) {
	db := newDB(t)
	rows := []*tRow{{Action: "a"}, nil}
	err := Seal(context.Background(), db, tSpec, rows)
	if err == nil || !strings.Contains(err.Error(), "rows[1] 为 nil") {
		t.Fatalf("rows[1] 为 nil 必须返回可判别错误，实际 err=%v", err)
	}
	if rows[0].ChainSeq != 0 || rows[0].ChainHash != "" {
		t.Fatalf("预检失败前不得回填合法行链字段，实际 seq=%d hash=%q", rows[0].ChainSeq, rows[0].ChainHash)
	}
	var n int64
	if err := db.Table("t_audit").Count(&n).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 0 {
		t.Fatalf("nil 元素预检失败后表内不应有插入，实际 %d 行", n)
	}
}

// TestSealAndVerifyRejectIncompleteSpec 钉住 Spec 缺任一函数字段时的 error 契约（非 panic）。
func TestSealAndVerifyRejectIncompleteSpec(t *testing.T) {
	db := newDB(t)
	base := tSpec
	cases := []struct {
		name string
		spec Spec[tRow]
	}{
		{"Fields nil", func() Spec[tRow] { s := base; s.Fields = nil; return s }()},
		{"Seq nil", func() Spec[tRow] { s := base; s.Seq = nil; return s }()},
		{"PrevHash nil", func() Spec[tRow] { s := base; s.PrevHash = nil; return s }()},
		{"Hash nil", func() Spec[tRow] { s := base; s.Hash = nil; return s }()},
		{"Set nil", func() Spec[tRow] { s := base; s.Set = nil; return s }()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := Seal(context.Background(), db, tc.spec, []*tRow{{Action: "a"}}); err == nil ||
				!strings.Contains(err.Error(), "Spec 字段不完整") {
				t.Fatalf("Seal 应返回 Spec 字段不完整，实际 %v", err)
			}
			if _, err := Verify(context.Background(), db, tc.spec, 0); err == nil ||
				!strings.Contains(err.Error(), "Spec 字段不完整") {
				t.Fatalf("Verify 应返回 Spec 字段不完整，实际 %v", err)
			}
		})
	}
}
