package tenant

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #468 回归模型：带 gorm.DeletedAt 的租户表——gorm 原生软删过滤与 tenant 自己
// 注入的 deleted_at IS NULL 是两份独立谓词。
type sdRow struct {
	ID        uint `gorm:"primaryKey"`
	TenantID  string
	Note      string
	DeletedAt gorm.DeletedAt
}

func (sdRow) TableName() string { return "sd_rows" }

// sdSeed：acme 有 alive(1) + 软删 gone(2)；globex 有 alive(3) + 软删 gone(4)。
func openSoftDeleteGormDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		t.Fatal(err)
	}
	if merr := db.AutoMigrate(&sdRow{}); merr != nil {
		t.Fatal(merr)
	}
	if rerr := Register(db); rerr != nil {
		t.Fatal(rerr)
	}
	bg := WithoutScope(context.Background())
	rows := []sdRow{
		{ID: 1, TenantID: "acme", Note: "alive"},
		{ID: 2, TenantID: "acme", Note: "gone"},
		{ID: 3, TenantID: "globex", Note: "g-alive"},
		{ID: 4, TenantID: "globex", Note: "g-gone"},
	}
	for i := range rows {
		if cerr := db.WithContext(bg).Create(&rows[i]).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}
	for _, id := range []uint{2, 4} {
		if derr := db.WithContext(bg).Delete(&sdRow{ID: id}).Error; derr != nil {
			t.Fatalf("seed soft delete %d: %v", id, derr)
		}
	}
	return db
}

func sdNotes(rows []sdRow) []string {
	notes := make([]string, 0, len(rows))
	for _, r := range rows {
		notes = append(notes, r.Note)
	}
	return notes
}

// TestWithDeletedAloneIncludesSoftDeletedRows：WithDeleted(ctx) 的 godoc 承诺
// 「查询包含软删除行」——单独使用（不叠加 gorm Unscoped()）就必须可见 gorm
// 原生软删行；旧实现只关掉 tenant 自注入那份谓词，gorm 自身的 deleted_at IS NULL
// 仍生效，结果静默只剩未删行。
func TestWithDeletedAloneIncludesSoftDeletedRows(t *testing.T) {
	db := openSoftDeleteGormDB(t)
	ctx := NewContext(context.Background(), "acme")

	var plain []sdRow
	if err := db.WithContext(ctx).Order("id").Find(&plain).Error; err != nil {
		t.Fatal(err)
	}
	if len(plain) != 1 || plain[0].Note != "alive" {
		t.Fatalf("默认查询应只见 alive 1 行, got %v", sdNotes(plain))
	}

	var withDel []sdRow
	if err := db.WithContext(WithDeleted(ctx)).Order("id").Find(&withDel).Error; err != nil {
		t.Fatal(err)
	}
	got := sdNotes(withDel)
	if len(got) != 2 || got[0] != "alive" || got[1] != "gone" {
		t.Fatalf("WithDeleted(ctx) 单独使用应见本租户 alive+gone 2 行, got %v", got)
	}
	for _, r := range withDel {
		if r.TenantID != "acme" {
			t.Errorf("WithDeleted 不得跨租户读取: %+v", r)
		}
	}
}

// TestWithDeletedRowChainIncludesSoftDeletedRows：Row() 链同口径（Row 回调链
// 也必须跳过 gorm 原生软删过滤）。
func TestWithDeletedRowChainIncludesSoftDeletedRows(t *testing.T) {
	db := openSoftDeleteGormDB(t)
	ctx := NewContext(context.Background(), "acme")

	q := db.WithContext(WithDeleted(ctx)).Model(&sdRow{}).Select("note").Where("id = ?", 2)
	row := q.Row()
	if row == nil {
		t.Fatal("Row() 返回 nil")
	}
	var note string
	if err := row.Scan(&note); err != nil {
		t.Fatalf("WithDeleted Row() 应读到软删行, got err=%v (chain err=%v)", err, q.Error)
	}
	if note != "gone" {
		t.Fatalf("WithDeleted Row() note=%q, want gone", note)
	}

	// 对照：不带 WithDeleted 的 Row() 仍看不到软删行（fail-closed 保持）。
	qc := db.WithContext(ctx).Model(&sdRow{}).Select("note").Where("id = ?", 2)
	rowc := qc.Row()
	if rowc == nil {
		t.Fatal("对照 Row() 返回 nil")
	}
	var noteC string
	if err := rowc.Scan(&noteC); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("默认 ctx Row() 对软删行应 sql.ErrNoRows, got %v (note=%q)", err, noteC)
	}
}

// TestWithDeletedPreservesDocumentedCombinations：既有组合语义不得回退——
//   - Unscoped() 单独用（ctx 无 WithDeleted）：tenant 谓词仍注入 deleted_at IS NULL
//     ⇒ 只见 alive；
//   - WithDeleted + Unscoped：可见软删行（既有用法）；
//   - WithDeleted 无租户 ctx：仍 ErrNoTenant fail-closed；
//   - WithDeleted 不改写面：Delete 仍走软删（不是硬删）。
func TestWithDeletedPreservesDocumentedCombinations(t *testing.T) {
	db := openSoftDeleteGormDB(t)
	ctx := NewContext(context.Background(), "acme")

	var onlyAlive []sdRow
	if err := db.WithContext(ctx).Unscoped().Order("id").Find(&onlyAlive).Error; err != nil {
		t.Fatal(err)
	}
	if len(onlyAlive) != 1 || onlyAlive[0].Note != "alive" {
		t.Fatalf("Unscoped 无 WithDeleted 应仍只见 alive（tenant 谓词在位）, got %v", sdNotes(onlyAlive))
	}

	var both []sdRow
	if err := db.WithContext(WithDeleted(ctx)).Unscoped().Order("id").Find(&both).Error; err != nil {
		t.Fatal(err)
	}
	if len(both) != 2 {
		t.Fatalf("WithDeleted+Unscoped 应见 2 行, got %v", sdNotes(both))
	}

	var noTenant []sdRow
	if err := db.WithContext(WithDeleted(context.Background())).Find(&noTenant).Error; !errors.Is(err, ErrNoTenant) {
		t.Fatalf("WithDeleted 无租户 ctx 应仍 ErrNoTenant, got %v", err)
	}

	// WithDeleted 不改写面：Delete 仍是软删（行仍在，deleted_at 非空）。
	if err := db.WithContext(WithDeleted(ctx)).Delete(&sdRow{ID: 1}).Error; err != nil {
		t.Fatalf("WithDeleted Delete: %v", err)
	}
	var count int64
	bg := WithoutScope(context.Background())
	if err := db.WithContext(bg).Unscoped().Model(&sdRow{}).Where("id IN ?", []uint{1, 2}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("WithDeleted Delete 应为软删（行仍在），实得 %d 行", count)
	}
}
