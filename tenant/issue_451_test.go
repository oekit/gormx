package tenant

import (
	"context"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// #451 回归模型：子查询与外层同表。
type subParent struct {
	ID       int64 `gorm:"primaryKey"`
	TenantID string
	Code     int
	Name     string
}

func (subParent) TableName() string { return "sub_parents" }

func openSubDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&subParent{}); err != nil {
		t.Fatal(err)
	}
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := WithoutScope(context.Background())
	rows := []subParent{
		{TenantID: "acme", Code: 2, Name: "acme-c2"},
		{TenantID: "acme", Code: 3, Name: "acme-c3"},
		{TenantID: "globex", Code: 2, Name: "globex-c2"},
	}
	for i := range rows {
		if cerr := db.WithContext(bg).Create(&rows[i]).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}
	return db
}

// #451 正确形态（T3b）：子查询链自带租户上下文——谓词进子查询体，外层
// 结果只含本租户行（命中本租户的 code=2 行）。
func TestSubquery_WithTenantContext(t *testing.T) {
	db := openSubDB(t)
	ctx := NewContext(context.Background(), "acme")

	sub := db.WithContext(ctx).Model(&subParent{}).Select("id").Where("code = ?", 2)
	var rows []subParent
	if err := db.WithContext(ctx).Where("id IN (?)", sub).Find(&rows).Error; err != nil {
		t.Fatalf("外层查询失败: %v", err)
	}
	if len(rows) != 1 || rows[0].Name != "acme-c2" {
		t.Fatalf("应只命中本租户 acme-c2，实得 %+v", rows)
	}

	// SQL 文本断言：子查询体内带租户谓词（外层也带）。
	dry := db.Session(&gorm.Session{DryRun: true})
	subDry := dry.WithContext(ctx).Model(&subParent{}).Select("id").Where("code = ?", 2)
	tx := dry.WithContext(ctx).Where("id IN (?)", subDry).Find(&[]subParent{})
	sql := tx.Statement.SQL.String()
	if strings.Count(sql, "tenant_id") < 2 {
		t.Fatalf("外层与子查询体内都应带 tenant_id 谓词: %s", sql)
	}
}

// #451 文档化边界（T3a）：直接从根 db 建的无租户上下文子链，内层
// ErrNoTenant 被 gorm 渲染层吞掉，子查询退化为 IN ()、外层 err=nil 0 行。
// 安全侧 fail-closed（不泄漏），但静默无信号——正确形态是 WithContext(ctx)
// 或 Subquery helper。本用例把该边界行为钉住，防修复/升级时漂移成别的形态。
func TestSubquery_WithoutTenantContext_DocumentedFailClosed(t *testing.T) {
	db := openSubDB(t)
	ctx := NewContext(context.Background(), "acme")

	sub := db.Model(&subParent{}).Select("id").Where("code = ?", 2) // 根 db：无租户 ctx
	var rows []subParent
	if err := db.WithContext(ctx).Where("id IN (?)", sub).Find(&rows).Error; err != nil {
		t.Fatalf("文档化边界：外层应 err=nil（静默 0 行），got %v", err)
	}
	if len(rows) != 0 {
		t.Fatalf("无租户 ctx 子链应 fail-closed 0 行，实得 %+v", rows)
	}
}

// #451 fail-loud 增强：tenant.Subquery 统一为子查询链注入 ctx，ctx 无租户
// 时构造期 panic（把静默 0 行变构造期显式失败）。
func TestSubquery_SelfAwareTenantContext(t *testing.T) {
	db := openSubDB(t)
	ctx := NewContext(context.Background(), "acme")
	build := func(tx *gorm.DB) *gorm.DB {
		return tx.Model(&subParent{}).Select("id").Where("code = ?", 2)
	}

	// 正常形态：返回链可作占位实参，只命中本租户行。
	sub := Subquery(ctx, db, build)
	var rows []subParent
	if err := db.WithContext(ctx).Where("id IN (?)", sub).Find(&rows).Error; err != nil {
		t.Fatalf("外层查询失败: %v", err)
	}
	if len(rows) != 1 || rows[0].Name != "acme-c2" {
		t.Fatalf("应只命中 acme-c2，实得 %+v", rows)
	}

	// ctx 无租户：构造期 panic（fail-fast，仓规总则①）。
	t.Run("ctx 无租户构造期 panic", func(t *testing.T) {
		defer func() {
			if recover() == nil {
				t.Fatal("Subquery 的 ctx 未声明租户应构造期 panic（#451）")
			}
		}()
		_ = Subquery(context.Background(), db, build)
	})

	// WithoutScope 逃生门放行：子查询链同样不注谓词（逃生门语义一致）。
	t.Run("WithoutScope 放行", func(t *testing.T) {
		bg := WithoutScope(context.Background())
		subAll := Subquery(bg, db, build)
		var all []subParent
		if err := db.WithContext(bg).Where("id IN (?)", subAll).Find(&all).Error; err != nil {
			t.Fatalf("WithoutScope 子查询失败: %v", err)
		}
		if len(all) != 2 { // 两个租户各一条 code=2
			t.Fatalf("WithoutScope 应命中两租户的 code=2 行，实得 %+v", all)
		}
	})

	// nil 参数 fail-fast。
	for name, fn := range map[string]func(){
		"nil db":    func() { _ = Subquery(ctx, nil, build) },
		"nil build": func() { _ = Subquery(ctx, db, nil) },
	} {
		t.Run(name+" 构造期 panic", func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("nil 参数应构造期 panic（仓规总则①）")
				}
			}()
			fn()
		})
	}
}
