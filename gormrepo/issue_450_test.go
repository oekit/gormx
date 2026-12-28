package gormrepo

import (
	"context"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/oekit/gormx/crud"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #450 回归模型：子表 + 父表各带 tenant_id，子表 Parent 外键指向父表。
type preloadParent struct {
	ID       int64 `gorm:"primaryKey"`
	TenantID int64
	Name     string
}

func (preloadParent) TableName() string { return "preload_parents" }

type preloadChild struct {
	ID       int64 `gorm:"primaryKey"`
	TenantID int64
	ParentID int64
	Name     string
	Parent   *preloadParent `gorm:"foreignKey:ParentID"`
}

func (preloadChild) TableName() string { return "preload_children" }

// setupPreloadDB 种子：租户 7 的 child 行 c8 的外键指向租户 8 的父行 pb；
// 租户 7 的另一行 c7 指向本租户父行 pa。
func setupPreloadDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&preloadParent{}, &preloadChild{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	parents := []preloadParent{
		{ID: 1, TenantID: 7, Name: "pa"},
		{ID: 2, TenantID: 8, Name: "pb"},
	}
	for i := range parents {
		if cerr := db.Create(&parents[i]).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}
	children := []preloadChild{
		{ID: 1, TenantID: 7, ParentID: 1, Name: "c7"},
		{ID: 2, TenantID: 7, ParentID: 2, Name: "evil"}, // 外键指到租户 8 的父行
	}
	for i := range children {
		if cerr := db.Create(&children[i]).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}
	return db
}

// #450 回归：WithQueryDecorator 行级 scope 必须同样作用于 crud.Query.Preload
// 触发的关联查询——租户 7 的 List 经 Preload("Parent") 不得读出租户 8 的父行
// （旧实现只装饰主查询，关联查询无 tenant 过滤，evil 行的 Parent=pb 泄漏）。
func TestQueryDecorator_ScopesPreloadQueries(t *testing.T) {
	db := setupPreloadDB(t)
	ctx7 := withTenant(context.Background(), 7)
	repo := NewGormRepository[preloadChild, int64](db, WithQueryDecorator[preloadChild](tenantDecorator))

	rows, total, err := repo.List(ctx7, crud.NewQuery().Preload("Parent"))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if total != 2 || len(rows) != 2 {
		t.Fatalf("主查询应得租户 7 的 2 行: total=%d len=%d", total, len(rows))
	}
	byName := map[string]preloadChild{}
	for _, row := range rows {
		byName[row.Name] = row
		if row.Parent != nil && row.Parent.TenantID != 7 {
			t.Fatalf("Preload 关联行泄漏他租户数据: child=%s parent=%+v", row.Name, *row.Parent)
		}
	}
	if got := byName["c7"].Parent; got == nil || got.ID != 1 || got.TenantID != 7 {
		t.Fatalf("本租户关联应正常加载 pa，实得 %+v", got)
	}
	if got := byName["evil"].Parent; got != nil {
		t.Fatalf("指向他租户父行的关联应为空，实得 %+v", *got)
	}
}

// #450：调用方自带的 Preload 条件与 scope 组合（不是覆盖）——Preload("Parent", "name = ?", "pb")
// 的 pb 属他租户，scope AND 调用方条件后两者都不得命中。
func TestQueryDecorator_PreloadComposesCallerConditions(t *testing.T) {
	db := setupPreloadDB(t)
	ctx7 := withTenant(context.Background(), 7)
	repo := NewGormRepository[preloadChild, int64](db, WithQueryDecorator[preloadChild](tenantDecorator))

	rows, _, err := repo.List(ctx7, crud.NewQuery().Preload("Parent", "name = ?", "pb"))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for _, row := range rows {
		if row.Parent != nil {
			t.Fatalf("调用方条件与 scope 组合后不应命中 pb（他租户）: child=%s parent=%+v", row.Name, *row.Parent)
		}
	}

	// 正对照：调用方条件命中本租户父行 → 正常加载。
	rows, _, err = repo.List(ctx7, crud.NewQuery().Preload("Parent", "name = ?", "pa"))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, row := range rows {
		if row.Name == "c7" {
			if row.Parent == nil || row.Parent.Name != "pa" {
				t.Fatalf("本租户条件应命中 pa，实得 %+v", row.Parent)
			}
			found = true
		}
	}
	if !found {
		t.Fatal("未找到 c7 行")
	}
}
