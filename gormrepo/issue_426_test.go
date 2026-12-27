package gormrepo

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/oekit/gormx/crud"
	"gorm.io/gorm"
)

// sameIDs 比较主键集合（顺序敏感：List 无显式 Order，但期望集合至多 1 条）。
func sameIDs(got, want []int64) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// #426 回归：查询带 Or 条件时租户谓词不得被 OR 化——WithQueryDecorator 的行级
// scope 与用户条件恒为 `tenant_id = ? AND (user-group)`。修复前 scope 经
// db.Scopes 延迟到用户 Where/Or 之后追加，clause.Where 把 SQL 拼成
// `name = ? OR code = ? AND tenant_id = ?` / `tenant_id = ? OR code = ?`，
// 租户 8 的行泄漏进租户 7 的结果。
func TestQueryDecorator_OrCannotEscapeTenantScope(t *testing.T) {
	db := setupTenantDB(t)
	// 固定主键：tenant 7 有 a/b，tenant 8 有 a/x。
	seed := []tenantUser{
		{ID: 1, Name: "a", TenantID: 7},
		{ID: 2, Name: "b", TenantID: 7},
		{ID: 3, Name: "a", TenantID: 8},
		{ID: 4, Name: "x", TenantID: 8},
	}
	for i := range seed {
		if err := db.Create(&seed[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	ctx7 := withTenant(context.Background(), 7)
	repo := NewGormRepository[tenantUser, int64](db, WithQueryDecorator[tenantUser](tenantDecorator))

	cases := []struct {
		name    string
		q       *crud.Query
		wantIDs []int64
	}{
		{"where+or", crud.NewQuery().Where("name", "=", "a").Or("name", "=", "x"), []int64{1}},
		{"or-only-matches-own", crud.NewQuery().Or("name", "=", "a"), []int64{1}},
		{"or-only-cross-tenant-value", crud.NewQuery().Or("name", "=", "x"), nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			list, total, err := repo.List(ctx7, tc.q)
			if err != nil {
				t.Fatalf("List: %v", err)
			}
			gotIDs := make([]int64, 0, len(list))
			for _, u := range list {
				gotIDs = append(gotIDs, u.ID)
			}
			if total != int64(len(tc.wantIDs)) || !sameIDs(gotIDs, tc.wantIDs) {
				t.Fatalf("List ids=%v total=%d, want ids %v（跨租户行不得泄漏）", gotIDs, total, tc.wantIDs)
			}

			count, err := repo.Count(ctx7, tc.q)
			if err != nil {
				t.Fatalf("Count: %v", err)
			}
			if count != int64(len(tc.wantIDs)) {
				t.Fatalf("Count = %d, want %d", count, len(tc.wantIDs))
			}

			exists, err := repo.Exists(ctx7, tc.q)
			if err != nil {
				t.Fatalf("Exists: %v", err)
			}
			if exists != (len(tc.wantIDs) > 0) {
				t.Fatalf("Exists = %v, want %v", exists, len(tc.wantIDs) > 0)
			}

			one, err := repo.GetOne(ctx7, tc.q)
			if len(tc.wantIDs) == 1 {
				if err != nil {
					t.Fatalf("GetOne: %v", err)
				}
				if one.ID != tc.wantIDs[0] {
					t.Fatalf("GetOne id = %d, want %d", one.ID, tc.wantIDs[0])
				}
			} else if !errors.Is(err, crud.ErrNotFound) {
				t.Fatalf("GetOne err = %v, want ErrNotFound", err)
			}
		})
	}

	// SQL 形态钉：decorator + Or-only、decorator + Where+Or 均须渲染为
	// `tenant_id = ? AND (`（修复前分别是 `tenant_id = ? OR ...` / `... OR ... AND tenant_id = ?`）。
	for _, tc := range []struct {
		name string
		q    *crud.Query
	}{
		{"where+or", crud.NewQuery().Where("name", "=", "a").Or("name", "=", "x")},
		{"or-only", crud.NewQuery().Or("name", "=", "a")},
	} {
		t.Run("sql/"+tc.name, func(t *testing.T) {
			dry := db.Session(&gorm.Session{DryRun: true})
			dryRepo := NewGormRepository[tenantUser, int64](dry, WithQueryDecorator[tenantUser](tenantDecorator))
			scoped, err := dryRepo.scopedDB(ctx7)
			if err != nil {
				t.Fatalf("scopedDB: %v", err)
			}
			// Statement.SQL.String() 保留 ? 占位符模板（logger 的 Explain 才会内联值）。
			tx := ApplyQuery(scoped.Model(&tenantUser{}), tc.q).Find(&[]tenantUser{})
			sql := tx.Statement.SQL.String()
			if !strings.Contains(sql, "tenant_id = ? AND (") {
				t.Errorf("SQL 未把租户谓词与用户条件组以 AND 组合: %q", sql)
			}
		})
	}
}
