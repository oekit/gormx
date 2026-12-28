package scoper

import (
	"strings"
	"testing"

	"gorm.io/gorm"
)

// #449 回归：Rule.Scope 经 db.Scopes 延迟挂接时，用户侧 .Or(...) 不得把可见性
// 谓词 OR 化。旧实现把谓词直接 db.Where 追加在尾部，clause.Where 平铺拼接
// 出让越权行的 SQL；修复后谓词在首位、用户条件整体括组 AND。
func TestRule_ScopeWithUserOr(t *testing.T) {
	db := newScoperDB(t)
	seedScopeRows(t, db)

	ownerOnly := NewRule[scopedTask]("uid", func(t scopedTask) int64 { return t.UID })
	withBuiltin := testRule()
	failClosed := NewRule[scopedTask]("", func(t scopedTask) int64 { return t.UID })

	cases := []struct {
		name  string
		rule  *Rule[scopedTask]
		sub   Subject
		query func(db *gorm.DB) *gorm.DB
		want  []string
	}{
		{
			name: "Where+Or（仅本人规则：uid8 的 others 不得泄漏）",
			rule: ownerOnly, sub: Subject{UID: 7},
			query: func(db *gorm.DB) *gorm.DB {
				return db.Where("title = ?", "mine-2").Or("title = ?", "others")
			},
			want: []string{"mine-2"},
		},
		{
			name: "Or-only（仅本人规则：谓词不得并入 OR 链）",
			rule: ownerOnly, sub: Subject{UID: 7},
			query: func(db *gorm.DB) *gorm.DB {
				return db.Or("title = ?", "others")
			},
			want: nil,
		},
		{
			name: "fail-closed 规则 + Where+Or（1=0 不得被 Or 短路）",
			rule: failClosed, sub: Subject{UID: 7},
			query: func(db *gorm.DB) *gorm.DB {
				return db.Where("title = ?", "mine-1").Or("title = ?", "others")
			},
			want: nil,
		},
		{
			name: "内置行规则 + Where+Or（只保护最后一个 OR 臂的旧缺陷）",
			rule: withBuiltin, sub: Subject{UID: 7},
			query: func(db *gorm.DB) *gorm.DB {
				return db.Where("title = ?", "others").Or("title = ?", "builtin")
			},
			want: []string{"builtin"},
		},
		{
			name: "纯 Where 对照（既有行为不变）",
			rule: ownerOnly, sub: Subject{UID: 7},
			query: func(db *gorm.DB) *gorm.DB {
				return db.Where("title = ?", "mine-1")
			},
			want: []string{"mine-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var rows []scopedTask
			if err := tc.query(db.Scopes(tc.rule.Scope(tc.sub))).Find(&rows).Error; err != nil {
				t.Fatalf("Find: %v", err)
			}
			got := make([]string, 0, len(rows))
			for _, row := range rows {
				if !tc.rule.Allows(row, tc.sub) {
					t.Errorf("越权行泄漏: %+v（sub %+v）", row, tc.sub)
				}
				got = append(got, row.Title)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("Title 集合 = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("Title[%d] = %q, want %q（全集 %v）", i, got[i], tc.want[i], got)
				}
			}
		})
	}
}

// TestRule_ScopeSQLGrouped 断言修复后的 SQL 形态：可见性谓词在 WHERE 首位，
// 既有用户条件整体被括成一组合并以 AND 连接（#449）。
func TestRule_ScopeSQLGrouped(t *testing.T) {
	db := newScoperDB(t)
	dry := db.Session(&gorm.Session{DryRun: true})

	rule := NewRule[scopedTask]("uid", func(t scopedTask) int64 { return t.UID })
	tx := dry.Model(&scopedTask{}).
		Scopes(rule.Scope(Subject{UID: 7})).
		Where("title = ?", "mine-2").
		Or("title = ?", "others").
		Find(&[]scopedTask{})
	sql := tx.Statement.SQL.String()
	uidIdx := strings.Index(sql, "uid")
	titleIdx := strings.Index(sql, "title")
	if uidIdx < 0 || titleIdx < 0 {
		t.Fatalf("SQL 缺少 uid 或 title: %s", sql)
	}
	if uidIdx > titleIdx {
		t.Errorf("可见性谓词应在用户条件之前（放首位）: %s", sql)
	}
	if !strings.Contains(sql, " AND (") {
		t.Errorf("用户条件应被括组并与谓词 AND 连接: %s", sql)
	}

	// fail-closed：1=0 放首位且与用户条件组 AND（不得形成 1=0 OR ...）
	tx = dry.Model(&scopedTask{}).
		Scopes(NewRule[scopedTask]("uid", nil).Scope(Subject{UID: 7})).
		Where("title = ?", "mine-1").
		Or("title = ?", "others").
		Find(&[]scopedTask{})
	sql = tx.Statement.SQL.String()
	if !strings.Contains(sql, "WHERE 1=0 AND (") {
		t.Errorf("fail-closed 形态应为 1=0 AND (用户条件组): %s", sql)
	}
}
