package gormrepo

import (
	"context"
	"strings"
	"testing"

	"github.com/oekit/gormx/crud"
	"github.com/oekit/pkg/pagination"
	"gorm.io/gorm"
)

// TestGroupedCountSQL_SingleScopeSelectOne DryRun SQL 断言（P1）：GroupBy 计数
// 子查询必须显式 SELECT 1（PG/MySQL ONLY_FULL_GROUP_BY 下 SELECT * + GROUP BY
// 直接报错），外层计数不得再套 queryDecorator（否则同一 scope 二次注入，引用
// 原表列/重复谓词）。
func TestGroupedCountSQL_SingleScopeSelectOne(t *testing.T) {
	db := setupTenantDB(t)
	dry := db.Session(&gorm.Session{DryRun: true})
	repo := NewGormRepository[tenantUser, int64](dry, WithQueryDecorator[tenantUser](tenantDecorator))
	ctx := withTenant(context.Background(), 7)

	sub, outer, err := repo.groupedCountDBs(ctx, crud.NewQuery().GroupBy("name"))
	if err != nil {
		t.Fatalf("groupedCountDBs: %v", err)
	}
	if sub == nil || outer == nil {
		t.Fatal("groupedCountDBs 应返回非 nil 子查询/外层语句")
	}
	var total int64
	tx := outer.Count(&total)
	if tx.Error != nil {
		t.Fatalf("DryRun Count: %v", tx.Error)
	}
	sql := tx.Statement.SQL.String()
	upper := strings.ToUpper(sql)
	if !strings.Contains(upper, "SELECT 1 FROM") {
		t.Errorf("GroupBy 计数子查询应显式 SELECT 1，got %q", sql)
	}
	if strings.Contains(upper, "SELECT *") {
		t.Errorf("GroupBy 计数子查询不得 SELECT *（PG/MySQL 分组规则报错），got %q", sql)
	}
	if !strings.Contains(upper, "GROUP BY") {
		t.Errorf("计数子查询应保留 GROUP BY，got %q", sql)
	}
	if got := strings.Count(sql, "tenant_id"); got != 1 {
		t.Errorf("queryDecorator 应只注入一次，got %d 次: %q", got, sql)
	}
	if len(tx.Statement.Vars) != 1 || tx.Statement.Vars[0] != int64(7) {
		t.Errorf("绑定参数应只有租户 scope 一个值 7，got %v", tx.Statement.Vars)
	}
}

// TestQueryDecorator_ListGroupBy_ScopedAndTotal 带 queryDecorator 的 sqlite
// GroupBy List 回归：租户 scope 限制分组可见面（只数本租户的组），total 为
// 分组数（子查询计数）而非行数；Count 与 PaginateList 的 GroupBy total 同口径。
func TestQueryDecorator_ListGroupBy_ScopedAndTotal(t *testing.T) {
	db := setupTenantDB(t)
	seed := []tenantUser{
		{Name: "g1", TenantID: 1},
		{Name: "g1", TenantID: 1},
		{Name: "g2", TenantID: 1},
		{Name: "g1", TenantID: 2},
		{Name: "g1", TenantID: 2},
		{Name: "g2", TenantID: 2},
		{Name: "g3", TenantID: 2},
	}
	for i := range seed {
		if err := db.Create(&seed[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	repo := NewGormRepository[tenantUser, int64](db, WithQueryDecorator[tenantUser](tenantDecorator))
	ctx1 := withTenant(context.Background(), 1)
	ctx2 := withTenant(context.Background(), 2)

	list, total, err := repo.List(ctx1, crud.NewQuery().GroupBy("name").Page(1, 1))
	if err != nil {
		t.Fatalf("List GroupBy tenant1: %v", err)
	}
	if total != 2 {
		t.Fatalf("tenant1 GroupBy total = %d, want 2（分组数，非行数）", total)
	}
	if len(list) != 1 {
		t.Fatalf("tenant1 GroupBy page1 len = %d, want 1", len(list))
	}
	_, totalPage2, err := repo.List(ctx1, crud.NewQuery().GroupBy("name").Page(2, 1))
	if err != nil {
		t.Fatalf("List GroupBy tenant1 page2: %v", err)
	}
	if totalPage2 != 2 {
		t.Fatalf("tenant1 第 2 页 total = %d, want 2", totalPage2)
	}

	cnt1, err := repo.Count(ctx1, crud.NewQuery().GroupBy("name"))
	if err != nil {
		t.Fatalf("Count GroupBy tenant1: %v", err)
	}
	if cnt1 != 2 {
		t.Fatalf("Count GroupBy tenant1 = %d, want 2（与 List total 同口径）", cnt1)
	}
	cnt2, err := repo.Count(ctx2, crud.NewQuery().GroupBy("name"))
	if err != nil {
		t.Fatalf("Count GroupBy tenant2: %v", err)
	}
	if cnt2 != 3 {
		t.Fatalf("Count GroupBy tenant2 = %d, want 3", cnt2)
	}

	// PaginateList 不自动套装饰器（包级函数契约），传裸 db 统计全部 3 个组：
	// 与 List/Count 的 GroupBy total 语义一致。
	resp, err := PaginateList[tenantUser](db, pagination.NewPageRequest(1, 10), crud.NewQuery().GroupBy("name"))
	if err != nil {
		t.Fatalf("PaginateList GroupBy: %v", err)
	}
	if resp.Total != 3 {
		t.Fatalf("PaginateList GroupBy Total = %d, want 3", resp.Total)
	}
	if len(resp.Items) != 3 {
		t.Fatalf("PaginateList GroupBy Items = %d, want 3", len(resp.Items))
	}

	// 与不带 GroupBy 的语义对照：行数仍按行统计。
	rowCount, err := repo.Count(ctx1, nil)
	if err != nil {
		t.Fatalf("Count rows tenant1: %v", err)
	}
	if rowCount != 3 {
		t.Fatalf("tenant1 行数 = %d, want 3", rowCount)
	}
}
