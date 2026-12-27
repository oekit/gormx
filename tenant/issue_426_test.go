package tenant

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// tenantOrRow 是 #426 回归的模型：带 code 列以复现 issue 探针的
// `note = 'a' OR code = 99` 形态。
type tenantOrRow struct {
	ID       int64 `gorm:"primaryKey"`
	TenantID string
	Note     string
	Code     int
}

func (tenantOrRow) TableName() string { return "tenant_or_rows" }

func openOrDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&tenantOrRow{}); err != nil {
		t.Fatal(err)
	}
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func seedOrRows(t *testing.T, db *gorm.DB, rows ...tenantOrRow) {
	t.Helper()
	bg := WithoutScope(context.Background())
	for i := range rows {
		if err := db.WithContext(bg).Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
}

func loadOrRow(t *testing.T, db *gorm.DB, id int64) tenantOrRow {
	t.Helper()
	var row tenantOrRow
	if err := db.WithContext(WithoutScope(context.Background())).Where("id = ?", id).First(&row).Error; err != nil {
		t.Fatalf("加载行 %d 失败（可能被跨租户误删）: %v", id, err)
	}
	return row
}

// assertTenantGroupedSQL 断言 SQL 中租户谓词位于首位且与括号条件组以 AND 组合
// （tenant_id 可能是裸列或反引号列，故从 tenant_id 起切看）。
func assertTenantGroupedSQL(t *testing.T, sqls []string) {
	t.Helper()
	found := false
	for _, sql := range sqls {
		idx := strings.Index(sql, "tenant_id")
		if idx < 0 {
			continue
		}
		if !strings.Contains(sql[idx:], "= ? AND (") {
			t.Errorf("SQL 未把租户谓词与用户条件组以 AND 组合: %q", sql)
			continue
		}
		found = true
	}
	if !found {
		t.Errorf("未找到含 tenant_id 谓词的 SQL: %q", sqls)
	}
}

// #426 回归：tenant.Register 的租户谓词在查询/更新/删除带 Or 条件时不得被
// OR 化——回调把用户条件整体包成一个括号组，与租户谓词以 AND 组合
// （`tenant_id = ? AND (user-group)`），globex 行不得被 acme 读到/改到/删到。
func TestRegister_OrCannotEscapeTenantScope(t *testing.T) {
	acme := NewContext(context.Background(), "acme")

	t.Run("query where+or", func(t *testing.T) {
		db := openOrDB(t)
		seedOrRows(t, db,
			tenantOrRow{ID: 1, TenantID: "acme", Note: "a", Code: 1},
			tenantOrRow{ID: 2, TenantID: "globex", Note: "a", Code: 99},
			tenantOrRow{ID: 3, TenantID: "globex", Note: "x", Code: 5},
		)
		var rows []tenantOrRow
		if err := db.WithContext(acme).Where("note = ?", "a").Or("code = ?", 99).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 1 || rows[0].ID != 1 {
			t.Fatalf("acme 查询应仅命中己方 id1，got %+v（globex 行泄漏）", rows)
		}
	})

	t.Run("query or-only", func(t *testing.T) {
		db := openOrDB(t)
		seedOrRows(t, db,
			tenantOrRow{ID: 1, TenantID: "acme", Note: "a", Code: 1},
			tenantOrRow{ID: 2, TenantID: "acme", Note: "b", Code: 2},
			tenantOrRow{ID: 3, TenantID: "globex", Note: "a", Code: 99},
		)
		var rows []tenantOrRow
		if err := db.WithContext(acme).Or("code = ?", 99).Find(&rows).Error; err != nil {
			t.Fatal(err)
		}
		if len(rows) != 0 {
			t.Fatalf("acme 无 code=99 行，应 0 行，got %+v（租户谓词被并入 OR 链）", rows)
		}
	})

	t.Run("update where+or", func(t *testing.T) {
		db := openOrDB(t)
		seedOrRows(t, db,
			tenantOrRow{ID: 1, TenantID: "acme", Note: "a", Code: 1},
			tenantOrRow{ID: 2, TenantID: "globex", Note: "z", Code: 99},
		)
		res := db.WithContext(acme).Model(&tenantOrRow{}).Where("note = ?", "nope").Or("code = ?", 99).Update("note", "HACKED")
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("acme 更新应影响 0 行，got %d（跨租户改写）", res.RowsAffected)
		}
		if got := loadOrRow(t, db, 2); got.Note != "z" {
			t.Fatalf("globex 行被改写: note=%q", got.Note)
		}
	})

	t.Run("update or-only", func(t *testing.T) {
		db := openOrDB(t)
		seedOrRows(t, db,
			tenantOrRow{ID: 1, TenantID: "acme", Note: "a", Code: 1},
			tenantOrRow{ID: 2, TenantID: "globex", Note: "b", Code: 5},
		)
		res := db.WithContext(acme).Model(&tenantOrRow{}).Or("code = ?", 5).Update("note", "HACKED")
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("acme 无 code=5 行，更新应影响 0 行，got %d", res.RowsAffected)
		}
		if got := loadOrRow(t, db, 2); got.Note != "b" {
			t.Fatalf("globex 行被改写: note=%q", got.Note)
		}
	})

	t.Run("delete where+or", func(t *testing.T) {
		db := openOrDB(t)
		seedOrRows(t, db,
			tenantOrRow{ID: 1, TenantID: "acme", Note: "x", Code: 1},
			tenantOrRow{ID: 2, TenantID: "globex", Note: "x", Code: 5},
		)
		res := db.WithContext(acme).Where("note = ?", "x").Or("code = ?", 5).Delete(&tenantOrRow{})
		if res.Error != nil {
			t.Fatal(res.Error)
		}
		if res.RowsAffected != 1 {
			t.Fatalf("acme 删除应仅影响己方 1 行，got %d", res.RowsAffected)
		}
		got := loadOrRow(t, db, 2)
		if got.ID != 2 || got.Note != "x" {
			t.Fatalf("globex 行被删除或改写: %+v", got)
		}
	})

	// SQL 形态钉：查询/更新/删除带 Or 均渲染为 `tenant_id = ? AND (`。
	t.Run("sql shape", func(t *testing.T) {
		db := openOrDB(t)
		cases := []struct {
			name string
			run  func(dry *gorm.DB) *gorm.DB
		}{
			{"query where+or", func(dry *gorm.DB) *gorm.DB {
				var rows []tenantOrRow
				return dry.WithContext(acme).Model(&tenantOrRow{}).Where("note = ?", "a").Or("code = ?", 99).Find(&rows)
			}},
			{"query or-only", func(dry *gorm.DB) *gorm.DB {
				var rows []tenantOrRow
				return dry.WithContext(acme).Model(&tenantOrRow{}).Or("code = ?", 99).Find(&rows)
			}},
			{"update where+or", func(dry *gorm.DB) *gorm.DB {
				return dry.WithContext(acme).Model(&tenantOrRow{}).Where("note = ?", "a").Or("code = ?", 99).Update("note", "h")
			}},
			{"delete where+or", func(dry *gorm.DB) *gorm.DB {
				return dry.WithContext(acme).Where("note = ?", "x").Or("code = ?", 5).Delete(&tenantOrRow{})
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				dry := db.Session(&gorm.Session{DryRun: true})
				res := tc.run(dry)
				if res.Error != nil {
					t.Fatalf("dry run: %v", res.Error)
				}
				// Statement.SQL.String() 保留 ? 占位符模板（logger 的 Explain 才会内联值）。
				sql := res.Statement.SQL.String()
				if sql == "" {
					t.Fatal("未捕获 SQL")
				}
				assertTenantGroupedSQL(t, []string{sql})
			})
		}
	})
}
