package tenant

// register_test.go —— 强制注入全行为面（glebarez sqlite 内存库，无外部依赖）。

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"testing"
	"time"
	"weak"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type tenantRow struct {
	ID        int64 `gorm:"primaryKey"`
	TenantID  string
	Note      string
	DeletedAt *time.Time
}

func (tenantRow) TableName() string { return "tenant_rows" }

// globalRow 无租户列/无软删列——全局基础设施表形态，注入必须跳过。
type globalRow struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
}

func (globalRow) TableName() string { return "global_rows" }

func openDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&tenantRow{}, &globalRow{}); err != nil {
		t.Fatal(err)
	}
	return db
}

// TestRegisterForcesTenantPredicate 租户隔离实查：acme 只见己行、无声明
// 查询 fail-closed 报 ErrNoTenant、显式 Default 桶才落 default 桶、
// WithoutScope 见全部。
func TestRegisterForcesTenantPredicate(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	seed := []tenantRow{
		{ID: 1, TenantID: "acme", Note: "a"},
		{ID: 2, TenantID: "acme", Note: "b"},
		{ID: 3, TenantID: "globex", Note: "c"},
	}
	for i := range seed {
		if err := db.WithContext(NewContext(ctx, seed[i].TenantID)).Create(&seed[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	var acme []tenantRow
	if err := db.WithContext(NewContext(ctx, "acme")).Find(&acme).Error; err != nil {
		t.Fatal(err)
	}
	if len(acme) != 2 {
		t.Fatalf("acme 应见 2 行, got %d", len(acme))
	}

	// 无声明 → fail-closed：回调直接报 ErrNoTenant，不静默回落 Default 桶。
	var def []tenantRow
	if err := db.WithContext(ctx).Find(&def).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("无租户声明查询应报 ErrNoTenant, got %v", err)
	}

	// 显式声明 Default 桶才查 default 桶（零行，数据都在 acme/globex）。
	if err := db.WithContext(NewContext(ctx, "")).Find(&def).Error; err != nil {
		t.Fatal(err)
	}
	if len(def) != 0 {
		t.Fatalf("default 桶应 0 行（数据都在 acme/globex）, got %d", len(def))
	}

	// 逃生门：WithoutScope 见全部。
	var all []tenantRow
	if err := db.WithContext(WithoutScope(ctx)).Find(&all).Error; err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 {
		t.Fatalf("WithoutScope 应见 3 行, got %d", len(all))
	}
}

// TestRegisterCreateBackfill 回填语义：tenant_id 零值从 ctx 回填；显式
// 写入优先（跨租户搬运等高级场景不被回调覆盖）。
func TestRegisterCreateBackfill(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	ctx := NewContext(context.Background(), "acme")

	var backfilled tenantRow // 零值 TenantID → 回填 acme
	if err := db.WithContext(ctx).Create(&backfilled).Error; err != nil {
		t.Fatal(err)
	}
	if backfilled.TenantID != "acme" {
		t.Fatalf("回填 tenant=%q, want acme", backfilled.TenantID)
	}

	explicit := tenantRow{TenantID: "globex"} // 显式写入优先
	if err := db.WithContext(ctx).Create(&explicit).Error; err != nil {
		t.Fatal(err)
	}
	if explicit.TenantID != "globex" {
		t.Fatalf("显式 tenant=%q 不应被覆盖, got %q", "globex", explicit.TenantID)
	}
}

// TestRegisterSoftDeletePredicate deleted_at 列在场 ⇒ 默认不可见软删行；
// WithDeleted 逃生门看得见。
func TestRegisterSoftDeletePredicate(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	ctx := NewContext(context.Background(), "acme")
	now := time.Now()
	rows := []tenantRow{
		{ID: 1, TenantID: "acme", Note: "alive"},
		{ID: 2, TenantID: "acme", Note: "dead", DeletedAt: &now},
	}
	for i := range rows {
		if err := db.WithContext(WithoutScope(ctx)).Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}

	var visible []tenantRow
	if err := db.WithContext(ctx).Find(&visible).Error; err != nil {
		t.Fatal(err)
	}
	if len(visible) != 1 || visible[0].Note != "alive" {
		t.Fatalf("默认应只见 alive 行, got %+v", visible)
	}

	var withDeleted []tenantRow
	if err := db.WithContext(WithDeleted(ctx)).Find(&withDeleted).Error; err != nil {
		t.Fatal(err)
	}
	if len(withDeleted) != 2 {
		t.Fatalf("WithDeleted 应见 2 行, got %d", len(withDeleted))
	}
}

// TestRegisterSkipsGlobalTables 无租户列的全局表：注入与回填都不影响，
// 且无租户声明的 ctx 下仍可正常读写（不触发 ErrNoTenant）。
func TestRegisterSkipsGlobalTables(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := db.WithContext(ctx).Create(&globalRow{Name: "g"}).Error; err != nil {
		t.Fatal(err)
	}
	var got []globalRow
	if err := db.WithContext(ctx).Find(&got).Error; err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("全局表应正常读写, got %d", len(got))
	}
}

// TestRegisterFailClosedMissingTenant 无租户声明的 Query/Update/Delete/Create
// 全部 fail-closed 报 ErrNoTenant（含实体显式写 tenant_id 的 Create——须
// WithoutScope 才算显式逃生）；WithoutScope 下 Create 照常。
func TestRegisterFailClosedMissingTenant(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	seedCtx := NewContext(context.Background(), "acme")
	if err := db.WithContext(seedCtx).Create(&tenantRow{ID: 1, TenantID: "acme", Note: "n"}).Error; err != nil {
		t.Fatal(err)
	}
	missing := context.Background()

	var rows []tenantRow
	if err := db.WithContext(missing).Find(&rows).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("Query 缺租户应报 ErrNoTenant, got %v", err)
	}
	if err := db.WithContext(missing).Model(&tenantRow{}).Where("id = ?", 1).Update("note", "x").Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("Update 缺租户应报 ErrNoTenant, got %v", err)
	}
	if err := db.WithContext(missing).Where("id = ?", 1).Delete(&tenantRow{}).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("Delete 缺租户应报 ErrNoTenant, got %v", err)
	}
	if err := db.WithContext(missing).Create(&tenantRow{ID: 2, Note: "backfill"}).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("Create（回填路径）缺租户应报 ErrNoTenant, got %v", err)
	}
	if err := db.WithContext(missing).Create(&tenantRow{ID: 3, TenantID: "globex", Note: "explicit"}).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("Create（显式 tenant_id）缺租户应报 ErrNoTenant, got %v", err)
	}

	// WithoutScope 逃生门：无租户声明可读写。
	if err := db.WithContext(WithoutScope(missing)).Create(&tenantRow{ID: 4, TenantID: "globex", Note: "esc"}).Error; err != nil {
		t.Fatalf("WithoutScope Create 应放行: %v", err)
	}
	var count int64
	if err := db.WithContext(WithoutScope(missing)).Model(&tenantRow{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("WithoutScope 行数=%d, want 2（种子 + 逃生门创建）", count)
	}
}

// TestLookupFromContextNoDefault：FromContext/Lookup 缺租户返回 ("", false)，
// 显式租户与显式 Default 桶均 ok=true。
func TestLookupFromContextNoDefault(t *testing.T) {
	if id, ok := FromContext(context.Background()); ok || id != "" {
		t.Fatalf("缺租户 FromContext = (%q,%v), want (\"\",false)", id, ok)
	}
	if id, ok := Lookup(nil); ok || id != "" { //nolint:staticcheck // SA1012：nil ctx 正是本测试点
		t.Fatalf("nil ctx Lookup = (%q,%v), want (\"\",false)", id, ok)
	}
	if id, ok := FromContext(NewContext(context.Background(), " acme ")); !ok || id != "acme" {
		t.Fatalf("显式租户 FromContext = (%q,%v), want (\"acme\",true)", id, ok)
	}
	if id, ok := Lookup(NewContext(context.Background(), "")); !ok || id != Default {
		t.Fatalf("显式空串 Lookup = (%q,%v), want (%q,true)", id, ok, Default)
	}
}

// TestRegisterFailLoud 重复注册（回调重名）必须报错——半注册 = 隔离静默失效。
func TestRegisterFailLoud(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	if err := Register(db); err == nil {
		t.Fatal("重复注册应返回 error（fail-loud）")
	}
	if err := Register(nil); err == nil {
		t.Fatal("nil db 应返回 error")
	}
}

// TestRegisterWithSoftDeleteOff 关掉软删除谓词：宿主自带软删方案时只注入租户谓词。
func TestRegisterWithSoftDeleteOff(t *testing.T) {
	db := openDB(t)
	if err := Register(db, WithSoftDeletePredicate(false)); err != nil {
		t.Fatal(err)
	}
	ctx := NewContext(context.Background(), "acme")
	now := time.Now()
	rows := []tenantRow{
		{ID: 1, TenantID: "acme", Note: "alive"},
		{ID: 2, TenantID: "acme", Note: "dead", DeletedAt: &now},
	}
	for i := range rows {
		if err := db.WithContext(WithoutScope(ctx)).Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	var visible []tenantRow
	if err := db.WithContext(ctx).Find(&visible).Error; err != nil {
		t.Fatal(err)
	}
	if len(visible) != 2 {
		t.Fatalf("软删谓词关闭后应见 2 行（宿主自负软删过滤）, got %d", len(visible))
	}
}

// TestRegisterUpdateDeleteScoped Update/Delete 同受谓词约束：跨租户改不到、删不到。
func TestRegisterUpdateDeleteScoped(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, tid := range []string{"acme", "globex"} {
		if err := db.WithContext(NewContext(ctx, tid)).Create(&tenantRow{TenantID: tid, Note: "n"}).Error; err != nil {
			t.Fatal(err)
		}
	}
	// acme 上下文里 Delete「全部」应只删 acme 行。
	res := db.WithContext(NewContext(ctx, "acme")).Where("1 = 1").Delete(&tenantRow{})
	if res.Error != nil {
		t.Fatal(res.Error)
	}
	if res.RowsAffected != 1 {
		t.Fatalf("acme 删除应影响 1 行, got %d", res.RowsAffected)
	}
	var remaining []tenantRow
	if err := db.WithContext(WithoutScope(ctx)).Find(&remaining).Error; err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 || remaining[0].TenantID != "globex" {
		t.Fatalf("globex 行应幸存, got %+v", remaining)
	}
}

// TestRegisterTableAndSchemaNilFailClosed 回归（P0）：裸 Table(...)（Schema nil）
// 与显式 Table 覆盖模型 schema（如 Model(&Global{}).Table("tenant_rows")）
// 此前直接 return 跳过注入——可跨租户改删/Create 任意租户行。修复后两者除非
// WithoutScope 一律以 ErrNoTenant fail-closed；正常 Model(&T{}) 与全局表不受影响。
func TestRegisterTableAndSchemaNilFailClosed(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := WithoutScope(context.Background())
	for _, row := range []tenantRow{
		{ID: 1, TenantID: "acme", Note: "a"},
		{ID: 2, TenantID: "globex", Note: "g"},
	} {
		if err := db.WithContext(bg).Create(&row).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := db.WithContext(context.Background()).Create(&globalRow{ID: 1, Name: "g"}).Error; err != nil {
		t.Fatal(err)
	}

	acme := NewContext(context.Background(), "acme")
	targetID := int64(2) // globex 行
	cases := []struct {
		name string
		run  func() *gorm.DB
	}{
		{"Table.Update(column,value)", func() *gorm.DB {
			return db.WithContext(acme).Table("tenant_rows").Where("id = ?", targetID).Update("note", "hacked")
		}},
		{"Table.Update(column,value) 无租户 ctx", func() *gorm.DB {
			return db.WithContext(context.Background()).Table("tenant_rows").Where("id = ?", targetID).Update("note", "hacked")
		}},
		{"Table.Updates(map)", func() *gorm.DB {
			return db.WithContext(acme).Table("tenant_rows").Where("id = ?", targetID).Updates(map[string]any{"note": "hacked"})
		}},
		{"Table.Create(map)", func() *gorm.DB {
			return db.WithContext(acme).Table("tenant_rows").Create(map[string]any{
				"id": 99, "tenant_id": "acme", "note": "injected",
			})
		}},
		{"Model(Global).Table(tenant_rows).Update", func() *gorm.DB {
			return db.WithContext(acme).Model(&globalRow{}).Table("tenant_rows").Where("id = ?", targetID).Update("note", "hacked")
		}},
		{"Table.Delete(map)", func() *gorm.DB {
			return db.WithContext(acme).Table("tenant_rows").Where("id = ?", targetID).Delete(map[string]any{})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := tc.run()
			if !errors.Is(res.Error, ErrNoTenant) {
				t.Fatalf("应 fail-closed 报 ErrNoTenant, got %v", res.Error)
			}
		})
	}

	// 跨租户改删不得发生、Create 不得落库。
	var globex tenantRow
	if err := db.WithContext(bg).Where("id = ?", targetID).First(&globex).Error; err != nil {
		t.Fatal(err)
	}
	if globex.Note != "g" {
		t.Fatalf("globex 行被跨租户改写: note=%q", globex.Note)
	}
	var total int64
	if err := db.WithContext(bg).Model(&tenantRow{}).Count(&total).Error; err != nil {
		t.Fatal(err)
	}
	if total != 2 {
		t.Fatalf("tenant_rows 行数=%d, want 2（Create(map) 被注入或删除发生）", total)
	}

	// 同表名显式 Table 与 schema 一致：正常注入租户谓词（0 行、不误伤）。
	res := db.WithContext(acme).Model(&tenantRow{}).Table("tenant_rows").Where("id = ?", targetID).Update("note", "hacked")
	if res.Error != nil {
		t.Fatalf("同表名 Table 不应误报: %v", res.Error)
	}
	if res.RowsAffected != 0 {
		t.Fatalf("acme 上下文不应改到 globex 行, RowsAffected=%d", res.RowsAffected)
	}

	// WithoutScope 逃生门放行各形态（含显式写入/跨租户运维）。
	if err := db.WithContext(bg).Table("tenant_rows").Where("id = ?", targetID).Update("note", "esc-update").Error; err != nil {
		t.Fatalf("WithoutScope Table.Update 应放行: %v", err)
	}
	if err := db.WithContext(bg).Table("tenant_rows").Where("id = ?", targetID).Updates(map[string]any{"note": "esc-updates"}).Error; err != nil {
		t.Fatalf("WithoutScope Table.Updates 应放行: %v", err)
	}
	if err := db.WithContext(bg).Model(&globalRow{}).Table("tenant_rows").Where("id = ?", targetID).Update("note", "esc-global").Error; err != nil {
		t.Fatalf("WithoutScope Model(Global).Table.Update 应放行: %v", err)
	}
	if err := db.WithContext(bg).Table("tenant_rows").Create(map[string]any{
		"id": 99, "tenant_id": "acme", "note": "esc-create",
	}).Error; err != nil {
		t.Fatalf("WithoutScope Table.Create 应放行: %v", err)
	}
	if err := db.WithContext(bg).Table("tenant_rows").Where("id = ?", 99).Delete(map[string]any{}).Error; err != nil {
		t.Fatalf("WithoutScope Table.Delete 应放行: %v", err)
	}
	globex = tenantRow{}
	if err := db.WithContext(bg).Where("id = ?", targetID).First(&globex).Error; err != nil {
		t.Fatal(err)
	}
	if globex.Note != "esc-global" {
		t.Fatalf("WithoutScope 更新应生效, got note=%q", globex.Note)
	}
}

// TestRegisterPartialFailureRollsBack 回归（P3/P2）：回调注册中途失败必须
// 摘除已注册回调并撤销 registered 登记——否则后续重试恒 ErrAlreadyRegistered，
// 且半注册状态残留（隔离面不完整却已生效）。
func TestRegisterPartialFailureRollsBack(t *testing.T) {
	const scopeName = "gormx:tenant:scope"
	const setName = "gormx:tenant:set"
	cases := []struct {
		name   string
		break_ func(t *testing.T, db *gorm.DB)
	}{
		{"Delete 阶段失败", func(t *testing.T, db *gorm.DB) {
			// 同名反向排序回调（After gorm:delete）使 Before("gorm:delete") 注册冲突
			if err := db.Callback().Delete().After("gorm:delete").Register(scopeName, func(*gorm.DB) {}); err != nil {
				t.Fatal(err)
			}
		}},
		{"Create 阶段失败", func(t *testing.T, db *gorm.DB) {
			if err := db.Callback().Create().After("gorm:create").Register(setName, func(*gorm.DB) {}); err != nil {
				t.Fatal(err)
			}
		}},
		{"Row 阶段失败", func(t *testing.T, db *gorm.DB) {
			if err := db.Callback().Row().After("gorm:row").Register(scopeName, func(*gorm.DB) {}); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := openDB(t)
			tc.break_(t, db)
			err := Register(db)
			if err == nil {
				t.Fatal("回调注册冲突应返回 error（fail-loud）")
			}
			if errors.Is(err, ErrAlreadyRegistered) {
				t.Fatalf("首次失败不应报 ErrAlreadyRegistered: %v", err)
			}
			// 已注册回调必须被摘除（冲突回调同样按同名清理），不残留半注册面。
			for _, caseCB := range []struct {
				name string
				get  func(string) func(*gorm.DB)
			}{
				{"Query", db.Callback().Query().Get},
				{"Update", db.Callback().Update().Get},
				{"Delete", db.Callback().Delete().Get},
				{"Row", db.Callback().Row().Get},
			} {
				if caseCB.get(scopeName) != nil {
					t.Fatalf("%s 回调未在失败回滚中摘除", caseCB.name)
				}
			}
			if db.Callback().Create().Get(setName) != nil {
				t.Fatal("Create 回调未在失败回滚中摘除")
			}
			// registered 登记已撤销：重试应成功（而不是 ErrAlreadyRegistered）。
			if err := Register(db); err != nil {
				t.Fatalf("失败回滚后重试 Register 应成功: %v", err)
			}
			if err := Register(db); !errors.Is(err, ErrAlreadyRegistered) {
				t.Fatalf("重试成功后再次注册应报 ErrAlreadyRegistered, got %v", err)
			}
			// 重试后的回调确实生效（租户隔离面完整）。
			ctx := NewContext(context.Background(), "acme")
			if err := db.WithContext(ctx).Create(&tenantRow{ID: 1, TenantID: "acme", Note: "ok"}).Error; err != nil {
				t.Fatal(err)
			}
			if err := db.WithContext(WithoutScope(context.Background())).Create(&tenantRow{ID: 2, TenantID: "globex", Note: "other"}).Error; err != nil {
				t.Fatal(err)
			}
			var rows []tenantRow
			if err := db.WithContext(ctx).Find(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].TenantID != "acme" {
				t.Fatalf("重试后的回调未生效: %+v", rows)
			}
		})
	}
}

// TestRegisterRowQueriesScoped 回归（#411）：Row()/Rows() 走独立的 gorm:row
// 回调链，此前未挂租户 scope——带租户 ctx 可跨租户读、无租户 ctx 也静默放行。
// 修复后 Row/Rows 与 Take/Find 同口径：acme 只见己行、无租户 ctx fail-closed
// 报 ErrNoTenant。
func TestRegisterRowQueriesScoped(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	acme := NewContext(bg, "acme")
	escape := WithoutScope(bg)
	globexRow := tenantRow{TenantID: "globex", Note: "secret-of-globex"}
	acmeRow := tenantRow{TenantID: "acme", Note: "acme-data"}
	for _, row := range []*tenantRow{&globexRow, &acmeRow} {
		if err := db.WithContext(escape).Create(row).Error; err != nil {
			t.Fatal(err)
		}
	}

	// 对照：Take 已注入谓词（acme 看不到 globex 行）。
	var got tenantRow
	if err := db.WithContext(acme).Where("id = ?", globexRow.ID).Take(&got).Error; !errors.Is(err, gorm.ErrRecordNotFound) {
		t.Fatalf("control Take(acme, globex): want ErrRecordNotFound, got %v", err)
	}

	// Row() 带 acme ctx 读 globex 行：谓词过滤后无行（不得读出 globex 数据）。
	row := db.WithContext(acme).Model(&tenantRow{}).Where("id = ?", globexRow.ID).Select("note").Row()
	if row != nil {
		var note string
		if err := row.Scan(&note); err == nil {
			t.Fatalf("LEAK: Row() 跨租户读出 note=%q", note)
		}
	}

	// Row() 带 acme ctx 读本租户行：正常可读。
	row = db.WithContext(acme).Model(&tenantRow{}).Where("id = ?", acmeRow.ID).Select("note").Row()
	if row == nil {
		t.Fatal("Row() 读本租户行返回 nil")
	}
	var note string
	if err := row.Scan(&note); err != nil {
		t.Fatalf("Row() 读本租户行: %v", err)
	}
	if note != "acme-data" {
		t.Fatalf("Row() note=%q, want acme-data", note)
	}

	// Rows() 带 acme ctx：只见 acme 行（globex 行不可见）。
	rows, err := db.WithContext(acme).Model(&tenantRow{}).Select("tenant_id", "note").Rows()
	if err != nil {
		t.Fatalf("Rows(acme): %v", err)
	}
	defer rows.Close()
	seen := map[string]string{}
	for rows.Next() {
		var tid, nt string
		if scanErr := rows.Scan(&tid, &nt); scanErr != nil {
			t.Fatalf("Rows scan: %v", scanErr)
		}
		seen[tid] = nt
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		t.Fatalf("Rows err: %v", rowsErr)
	}
	if _, leaked := seen["globex"]; leaked {
		t.Fatalf("LEAK: Rows(acme) 看到 globex 行: %v", seen)
	}
	if seen["acme"] != "acme-data" {
		t.Fatalf("Rows(acme) 未见 acme 行: %v", seen)
	}

	// 无租户 ctx：Row()/Rows() 一律 fail-closed（不得静默返回数据）。
	noTenantRows, noTenantErr := db.WithContext(bg).Model(&tenantRow{}).Where("id = ?", globexRow.ID).Select("note").Rows()
	if !errors.Is(noTenantErr, ErrNoTenant) {
		t.Fatalf("Rows(无租户 ctx) 应报 ErrNoTenant, got %v", noTenantErr)
	}
	if noTenantRows != nil {
		// 失败路径理论上是 nil；若不 nil 也要收尾并判失败（不静默）。
		defer func() { _ = noTenantRows.Close() }()
		if rowsErr := noTenantRows.Err(); rowsErr != nil {
			t.Logf("Rows(无租户 ctx) rows.Err(): %v", rowsErr)
		}
		t.Fatalf("Rows(无租户 ctx) 应返回 nil *sql.Rows，got %v", noTenantRows)
	}
	row = db.WithContext(bg).Model(&tenantRow{}).Where("id = ?", globexRow.ID).Select("note").Row()
	if row != nil {
		var nt string
		if noTenantScanErr := row.Scan(&nt); noTenantScanErr == nil {
			t.Fatalf("LEAK: Row(无租户 ctx) 读出 note=%q（应 fail-closed）", nt)
		}
	}

	// 逃生门：WithoutScope 的 Row()/Rows() 见全部。
	all, err := db.WithContext(escape).Model(&tenantRow{}).Select("tenant_id").Rows()
	if err != nil {
		t.Fatalf("Rows(WithoutScope): %v", err)
	}
	defer all.Close()
	n := 0
	for all.Next() {
		n++
	}
	if err := all.Err(); err != nil {
		t.Fatalf("Rows(WithoutScope) rows.Err(): %v", err)
	}
	if n != 2 {
		t.Fatalf("Rows(WithoutScope) 行数=%d, want 2", n)
	}
}

// TestRegisterRowWithoutTenantCtxScanSafe 回归（#421）：无租户 ctx 下 Row()
// 此前返回 nil *sql.Row（gorm Row() 在回调报错后 Statement.Dest 不是
// *sql.Row 即返回 nil），调用方照 GORM 文档写法紧接 .Scan/.Err 直接 nil 解
// 引用 panic。修复后 Row 链 fail-closed 返回非 nil *sql.Row：.Scan 返回
// sql.ErrNoRows、.Err 不 panic、读不到任何数据，且链上 q.Error 仍可
// errors.Is 判定 ErrNoTenant。
func TestRegisterRowWithoutTenantCtxScanSafe(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	escape := WithoutScope(bg)
	globexRow := tenantRow{TenantID: "globex", Note: "secret-of-globex"}
	if err := db.WithContext(escape).Create(&globexRow).Error; err != nil {
		t.Fatal(err)
	}

	q := db.WithContext(bg).Model(&tenantRow{}).Where("id = ?", globexRow.ID).Select("tenant_id", "note")
	row := q.Row()
	if row == nil {
		t.Fatal("Row(无租户 ctx) 返回 nil *sql.Row：调用方 .Scan/.Err 会 nil 解引用 panic")
	}
	// 可安全调用 .Err()（不 panic）。
	if err := row.Err(); err != nil && !errors.Is(err, sql.ErrNoRows) {
		t.Logf("row.Err(): %v", err)
	}
	var tid, note string
	scanErr := row.Scan(&tid, &note)
	if scanErr == nil {
		t.Fatalf("LEAK: Row(无租户 ctx) Scan 成功，读到 tenant_id=%q note=%q", tid, note)
	}
	if !errors.Is(scanErr, sql.ErrNoRows) {
		t.Fatalf("Row(无租户 ctx).Scan 应返回 sql.ErrNoRows, got %v", scanErr)
	}
	if tid != "" || note != "" {
		t.Fatalf("LEAK: Row(无租户 ctx) Scan 失败仍写入 tenant_id=%q note=%q", tid, note)
	}
	if !errors.Is(q.Error, ErrNoTenant) {
		t.Fatalf("Row(无租户 ctx) 链上 q.Error 应可识别 ErrNoTenant, got %v", q.Error)
	}
}

// TestRegisterBatchAndMapCreateBackfill 回归（#412）：批量 slice
// Create(&[]T{...}) 与 Model(&T{}).Create(map) 在 Create 回调里 ReflectValue
// 是整个 slice/map，此前直接 f.ValueOf 触发 reflect panic（进程崩溃）。修复
// 后逐元素/逐键回填 tenant_id（显式写入优先），无租户 ctx 仍 ErrNoTenant。
func TestRegisterBatchAndMapCreateBackfill(t *testing.T) {
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := context.Background()
	acme := NewContext(bg, "acme")
	escape := WithoutScope(bg)

	users := []tenantRow{{Note: "a"}, {Note: "b"}}
	if err := db.WithContext(acme).Create(&users).Error; err != nil {
		t.Fatalf("批量 slice Create: %v", err)
	}
	for i, u := range users {
		if u.TenantID != "acme" {
			t.Fatalf("批量 slice[%d] tenant_id=%q, want acme", i, u.TenantID)
		}
	}

	// 批量内显式写入优先，零值元素仍回填。
	mixed := []tenantRow{{TenantID: "globex", Note: "g"}, {Note: "c"}}
	if err := db.WithContext(acme).Create(&mixed).Error; err != nil {
		t.Fatalf("批量 slice 混写 Create: %v", err)
	}
	if mixed[0].TenantID != "globex" {
		t.Fatalf("显式 tenant_id=%q 被覆盖", mixed[0].TenantID)
	}
	if mixed[1].TenantID != "acme" {
		t.Fatalf("零值元素 tenant_id=%q, want acme", mixed[1].TenantID)
	}

	// Model(&T{}).Create(map)：map 键回填。
	if err := db.WithContext(acme).Model(&tenantRow{}).Create(map[string]any{"note": "m"}).Error; err != nil {
		t.Fatalf("Model.Create(map): %v", err)
	}
	var mrow tenantRow
	if err := db.WithContext(escape).Where("note = ?", "m").First(&mrow).Error; err != nil {
		t.Fatalf("读回 map create 行: %v", err)
	}
	if mrow.TenantID != "acme" {
		t.Fatalf("map create tenant_id=%q, want acme", mrow.TenantID)
	}

	// map 显式写入优先。
	if err := db.WithContext(acme).Model(&tenantRow{}).Create(map[string]any{"tenant_id": "globex", "note": "mg"}).Error; err != nil {
		t.Fatalf("Model.Create(map 显式): %v", err)
	}
	var grow tenantRow
	if err := db.WithContext(escape).Where("note = ?", "mg").First(&grow).Error; err != nil {
		t.Fatal(err)
	}
	if grow.TenantID != "globex" {
		t.Fatalf("map 显式 tenant_id=%q 被覆盖", grow.TenantID)
	}

	// 无租户 ctx：两种形态都 fail-closed ErrNoTenant（不得 panic/落库）。
	if err := db.WithContext(bg).Create(&[]tenantRow{{Note: "no-tenant"}}).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("批量 slice 无租户 ctx 应报 ErrNoTenant, got %v", err)
	}
	if err := db.WithContext(bg).Model(&tenantRow{}).Create(map[string]any{"note": "no-tenant"}).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("map Create 无租户 ctx 应报 ErrNoTenant, got %v", err)
	}
}

// TestRegisterRegistryDoesNotRetainClosedDB 回归（#415）：registered 此前用
// *gorm.DB 作强键，Close 且丢弃的实例永不可 GC。改用弱键 + runtime.AddCleanup
// 后，登记表不再钉住实例——仅以 weak.Pointer 观察时 GC 后实例即可回收。
// （不用 SetFinalizer 观察：gorm.DB 内部有引用环，带 finalizer 的环本身不保证
// 触发 finalizer，与登记表无关。）
func TestRegisterRegistryDoesNotRetainClosedDB(t *testing.T) {
	var wp weak.Pointer[gorm.DB]
	func() {
		db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
		if err != nil {
			t.Fatal(err)
		}
		wp = weak.Make(db)
		if err := Register(db); err != nil {
			t.Fatal(err)
		}
		if raw, err := db.DB(); err == nil {
			_ = raw.Close()
		}
	}()

	for i := 0; i < 100; i++ {
		runtime.GC()
		if wp.Value() == nil {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("closed+dropped *gorm.DB 仍被 tenant.Register 全局登记持有（弱引用未清空）")
}

// TestNormalizeAndKey 归一单出口与复合键形态。
func TestNormalizeAndKey(t *testing.T) {
	if got := Normalize("  "); got != Default {
		t.Fatalf("空白归一=%q, want %q", got, Default)
	}
	if got := Normalize(" acme "); got != "acme" {
		t.Fatalf("去空白归一=%q, want acme", got)
	}
	if got := Key("acme", "cache/x"); got != "acme/cache/x" {
		t.Fatalf("Key=%q", got)
	}
	if got := Key("", ""); got != Default {
		t.Fatalf("空 Key=%q, want %q", got, Default)
	}
}
