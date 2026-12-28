package tenant

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// #452 回归模型：两张都带 tenant_id 的租户表 + 关联 JOIN（gorm 标准
// Joins("Parent") 形态）。
type joinParent struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	Name     string
}

func (joinParent) TableName() string { return "join_parents" }

type joinChild struct {
	ID       uint `gorm:"primaryKey"`
	TenantID string
	ParentID uint
	Name     string
	Parent   *joinParent `gorm:"foreignKey:ParentID"`
}

func (joinChild) TableName() string { return "join_children" }

type tenantSQLRecorder struct {
	sqls []string
}

func (r *tenantSQLRecorder) LogMode(gormlogger.LogLevel) gormlogger.Interface { return r }
func (r *tenantSQLRecorder) Info(context.Context, string, ...any)             {}
func (r *tenantSQLRecorder) Warn(context.Context, string, ...any)             {}
func (r *tenantSQLRecorder) Error(context.Context, string, ...any)            {}
func (r *tenantSQLRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.sqls = append(r.sqls, sql)
}

// #452 回归：主查询 JOIN 另一张同带租户列的表时，注入谓词必须带表限定
// （j_children.tenant_id）——裸列名 tenant_id 会撞名、SQLite 直接报
// "ambiguous column name: tenant_id"。修好后 JOIN 查询成功且只返回本租户行。
func TestRegisterJoinBetweenTenantTables(t *testing.T) {
	rec := &tenantSQLRecorder{}
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{Logger: rec})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.AutoMigrate(&joinParent{}, &joinChild{}); err != nil {
		t.Fatal(err)
	}
	if err := Register(db); err != nil {
		t.Fatal(err)
	}

	bg := WithoutScope(context.Background())
	pa := joinParent{TenantID: "acme", Name: "pa"}
	pg := joinParent{TenantID: "globex", Name: "pg"}
	for _, p := range []*joinParent{&pa, &pg} {
		if cerr := db.WithContext(bg).Create(p).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}
	ca := joinChild{TenantID: "acme", ParentID: pa.ID, Name: "ca"}
	cg := joinChild{TenantID: "globex", ParentID: pg.ID, Name: "cg"}
	for _, c := range []*joinChild{&ca, &cg} {
		if cerr := db.WithContext(bg).Create(c).Error; cerr != nil {
			t.Fatal(cerr)
		}
	}

	var rows []joinChild
	qerr := db.WithContext(NewContext(context.Background(), "acme")).
		Model(&joinChild{}).
		Joins("Parent").
		Order("join_children.id").
		Find(&rows).Error
	if qerr != nil {
		t.Fatalf("两张租户表 JOIN 查询失败（谓词未带表限定？）: %v（SQL: %q）", qerr, rec.sqls)
	}
	if len(rows) != 1 || rows[0].Name != "ca" {
		t.Fatalf("JOIN 结果应只含 acme 的行，实得 %+v", rows)
	}
	if rows[0].Parent == nil || rows[0].Parent.TenantID != "acme" || rows[0].Parent.Name != "pa" {
		t.Fatalf("关联 Parent 应为本租户的 pa，实得 %+v", rows[0].Parent)
	}

	// 谓词必须是表限定的形态
	joined := strings.Join(rec.sqls, "\n")
	if !strings.Contains(joined, "`join_children`.`tenant_id`") {
		t.Errorf("SQL 中未出现表限定的 tenant_id 谓词: %q", joined)
	}
}
