package tenant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// #462 回归模型：带租户列的父子表，Parent 上的 Code 用于验证关联列过滤面。
type tjParent struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	Name     string
	Code     int
}

func (tjParent) TableName() string { return "tj_parents" }

type tjChild struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	ParentID uint
	Note     string
	Parent   *tjParent `gorm:"foreignKey:ParentID"`
}

func (tjChild) TableName() string { return "tj_children" }

// tjSoftParent / tjSoftChild：带软删除列的关联表（deleted_at IS NULL 同形态）。
type tjSoftParent struct {
	ID        uint `gorm:"primaryKey"`
	TenantID  string
	Name      string
	DeletedAt gorm.DeletedAt
}

func (tjSoftParent) TableName() string { return "tj_soft_parents" }

type tjSoftChild struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	ParentID uint
	Note     string
	Parent   *tjSoftParent `gorm:"foreignKey:ParentID"`
}

func (tjSoftChild) TableName() string { return "tj_soft_children" }

// tjRoot / tjMid / tjLeaf：三层嵌套关联（Joins("Mid.Root")）。
type tjRoot struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	Name     string
}

func (tjRoot) TableName() string { return "tj_roots" }

type tjMid struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	RootID   uint
	Root     *tjRoot `gorm:"foreignKey:RootID"`
}

func (tjMid) TableName() string { return "tj_mids" }

type tjLeaf struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	MidID    uint
	Mid      *tjMid `gorm:"foreignKey:MidID"`
}

func (tjLeaf) TableName() string { return "tj_leaves" }

func newTenantJoinDB(t *testing.T) (*gorm.DB, *tenantSQLRecorder) {
	t.Helper()
	rec := &tenantSQLRecorder{}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: rec})
	if err != nil {
		t.Fatal(err)
	}
	if merr := db.AutoMigrate(&tjParent{}, &tjChild{}, &tjSoftParent{}, &tjSoftChild{}, &tjRoot{}, &tjMid{}, &tjLeaf{}); merr != nil {
		t.Fatal(merr)
	}
	if rerr := Register(db); rerr != nil {
		t.Fatal(rerr)
	}
	return db, rec
}

func tjSeed(t *testing.T, db *gorm.DB, rows ...any) {
	t.Helper()
	bg := WithoutScope(context.Background())
	for _, row := range rows {
		if err := db.WithContext(bg).Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
}

// #462 核心回归：Joins("Parent") 的关联表必须带租户谓词——跨租户外键的子行
// 加载不到他租户父行（Parent == nil），同租户父行照常加载；与 Preload 结果
// 一致；他租户独有的关联列值不能被当作过滤条件命中。
func TestRegisterJoinsScopesRelationTable(t *testing.T) {
	db, rec := newTenantJoinDB(t)

	pa := tjParent{TenantID: "acme", Name: "acme-plan", Code: 1}
	pg := tjParent{TenantID: "globex", Name: "globex-secret-plan", Code: 2}
	tjSeed(t, db, &pa, &pg)

	legit := tjChild{TenantID: "acme", ParentID: pa.ID, Note: "legit"}
	attacker := tjChild{TenantID: "acme", ParentID: pg.ID, Note: "attacker"}
	gc := tjChild{TenantID: "globex", ParentID: pg.ID, Note: "globex-child"}
	tjSeed(t, db, &legit, &attacker, &gc)

	ctx := NewContext(context.Background(), "acme")
	var rows []tjChild
	if err := db.WithContext(ctx).Joins("Parent").Order("tj_children.id").Find(&rows).Error; err != nil {
		t.Fatalf("Joins 查询失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("主表仍只应返回本租户 2 行，实得 %d 行: %+v", len(rows), rows)
	}
	byNote := map[string]tjChild{}
	for _, row := range rows {
		byNote[row.Note] = row
	}
	if p := byNote["legit"].Parent; p == nil || p.TenantID != "acme" || p.Name != "acme-plan" {
		t.Errorf("同租户父行应照常加载，实得 %+v", p)
	}
	if p := byNote["attacker"].Parent; p != nil {
		t.Errorf("跨租户外键的子行经 Joins 加载到他租户父行: %+v（期望 nil）", p)
	}

	// 对照：同一份数据 Preload 已隔离（关联子查询走完整回调面）。
	var pre []tjChild
	if err := db.WithContext(ctx).Preload("Parent").Order("tj_children.id").Find(&pre).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	for _, row := range pre {
		if row.Note == "attacker" && row.Parent != nil {
			t.Errorf("Preload 对照应已隔离他租户父行，实得 %+v", row.Parent)
		}
	}

	// A3：他租户独有的关联列值不能当过滤条件命中。
	var leaked []tjChild
	if err := db.WithContext(ctx).Joins("Parent").Where("Parent.code = ?", 2).Find(&leaked).Error; err != nil {
		t.Fatalf("Joins+Where(code=2) 查询失败: %v", err)
	}
	if len(leaked) != 0 {
		t.Errorf("他租户独有的 Parent.code 不应命中，实得 %d 行: %+v", len(leaked), leaked)
	}
	var mine []tjChild
	if err := db.WithContext(ctx).Joins("Parent").Where("Parent.code = ?", 1).Find(&mine).Error; err != nil {
		t.Fatalf("Joins+Where(code=1) 查询失败: %v", err)
	}
	if len(mine) != 1 || mine[0].Note != "legit" {
		t.Errorf("本租户 Parent.code 应命中 legit 一行，实得 %+v", mine)
	}

	// InnerJoins：关联表谓词进 ON 等价于按关联表过滤，跨租户子行整行被滤掉。
	var inner []tjChild
	if err := db.WithContext(ctx).InnerJoins("Parent").Order("tj_children.id").Find(&inner).Error; err != nil {
		t.Fatalf("InnerJoins 查询失败: %v", err)
	}
	if len(inner) != 1 || inner[0].Note != "legit" {
		t.Errorf("InnerJoins 应只命中同租户父行的 legit，实得 %+v", inner)
	}

	// 用户显式 Joins("Parent", db.Where(...)) 的条件保留，且与租户谓词 AND。
	cond := db.Session(&gorm.Session{NewDB: true}).Where("Parent.code = ?", 1)
	var withCond []tjChild
	if err := db.WithContext(ctx).Joins("Parent", cond).Order("tj_children.id").Find(&withCond).Error; err != nil {
		t.Fatalf("Joins(Conds) 查询失败: %v", err)
	}
	if len(withCond) != 2 {
		t.Fatalf("JOIN 条件不应裁掉主表行，实得 %d 行", len(withCond))
	}
	for _, row := range withCond {
		if row.Note == "legit" && row.Parent == nil {
			t.Errorf("用户条件 code=1 应保留，legit 父行应加载")
		}
		if row.Note == "attacker" && row.Parent != nil {
			t.Errorf("用户条件与租户谓词应 AND：attacker 父行仍应为 nil，实得 %+v", row.Parent)
		}
	}

	// SQL 形态：关联 JOIN 的 ON 里出现带关联表别名的 tenant_id 谓词。
	joined := strings.Join(rec.sqls, "\n")
	if !strings.Contains(joined, "`Parent`.`tenant_id`") {
		t.Errorf("SQL 中未出现关联表限定的 tenant_id 谓词: %q", joined)
	}
}

// #462 软删除：关联表带 deleted_at 时，Joins 的 ON 同形态注入 deleted_at IS NULL。
func TestRegisterJoinsSoftDeleteOnRelation(t *testing.T) {
	db, _ := newTenantJoinDB(t)
	alive := tjSoftParent{TenantID: "acme", Name: "alive"}
	gone := tjSoftParent{TenantID: "acme", Name: "gone"}
	tjSeed(t, db, &alive, &gone)
	// 在无租户谓词下逻辑删除 gone（显式写 deleted_at）
	if err := db.WithContext(WithoutScope(context.Background())).Unscoped().
		Model(&tjSoftParent{}).Where("id = ?", gone.ID).
		Update("deleted_at", gorm.DeletedAt{Time: time.Now(), Valid: true}).Error; err != nil {
		t.Fatalf("soft delete seed: %v", err)
	}
	cAlive := tjSoftChild{TenantID: "acme", ParentID: alive.ID, Note: "alive"}
	cGone := tjSoftChild{TenantID: "acme", ParentID: gone.ID, Note: "gone"}
	tjSeed(t, db, &cAlive, &cGone)

	ctx := NewContext(context.Background(), "acme")
	var rows []tjSoftChild
	if err := db.WithContext(ctx).Joins("Parent").Order("tj_soft_children.id").Find(&rows).Error; err != nil {
		t.Fatalf("Joins 查询失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("主表仍应返回 2 行，实得 %d", len(rows))
	}
	for _, row := range rows {
		switch row.Note {
		case "alive":
			if row.Parent == nil || row.Parent.Name != "alive" {
				t.Errorf("未软删父行应加载，实得 %+v", row.Parent)
			}
		case "gone":
			if row.Parent != nil {
				t.Errorf("软删父行不应经 Joins 加载，实得 %+v", row.Parent)
			}
		}
	}
}

// #462 嵌套关联 Joins("Mid.Root")：逐段关联表各取自己别名的租户谓词。
func TestRegisterJoinsNestedRelation(t *testing.T) {
	db, _ := newTenantJoinDB(t)
	ra := tjRoot{TenantID: "acme", Name: "ra"}
	rg := tjRoot{TenantID: "globex", Name: "rg"}
	tjSeed(t, db, &ra, &rg)

	ma := tjMid{TenantID: "acme", RootID: ra.ID}
	mg := tjMid{TenantID: "acme", RootID: rg.ID} // 跨租户 RootID
	tjSeed(t, db, &ma, &mg)

	la := tjLeaf{TenantID: "acme", MidID: ma.ID}
	lb := tjLeaf{TenantID: "acme", MidID: mg.ID}
	tjSeed(t, db, &la, &lb)

	ctx := NewContext(context.Background(), "acme")
	var rows []tjLeaf
	if err := db.WithContext(ctx).Joins("Mid.Root").Order("tj_leaves.id").Find(&rows).Error; err != nil {
		t.Fatalf("嵌套 Joins 查询失败: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("主表应返回 2 行，实得 %d", len(rows))
	}
	for _, row := range rows {
		switch row.ID {
		case la.ID:
			if row.Mid == nil || row.Mid.Root == nil || row.Mid.Root.TenantID != "acme" {
				t.Errorf("同租户嵌套关联应完整加载，实得 Mid=%+v Root=%+v", row.Mid, row.Mid.Root)
			}
		case lb.ID:
			if row.Mid == nil {
				t.Errorf("同租户中间关联 Mid 应加载，实得 nil")
				continue
			}
			if row.Mid.Root != nil {
				t.Errorf("嵌套末段跨租户 Root 应被谓词拦下为 nil，实得 %+v", row.Mid.Root)
			}
		}
	}
}
