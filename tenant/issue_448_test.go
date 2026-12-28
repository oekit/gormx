package tenant

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	gormlogger "gorm.io/gorm/logger"
)

// #448 回归模型：复刻 issue 探针的 trow（id 主键 + tenant_id + note + code）。
type upsertRow struct {
	ID       int64 `gorm:"primaryKey"`
	TenantID string
	Note     string
	Code     int64
}

func (upsertRow) TableName() string { return "upsert_rows" }

// upsertGlobal 无租户列的全局基础设施表：UpdateAll upsert 不受租户守卫影响。
type upsertGlobal struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
}

func (upsertGlobal) TableName() string { return "upsert_globals" }

// mysqlNameDialector 用 sqlite 承载、只把方言名报成 mysql：本机无 MySQL，
// 用于验证 MySQL 方言路径的 fail-closed 行为（守卫只看 Dialector.Name()）。
type mysqlNameDialector struct {
	gorm.Dialector
}

func (mysqlNameDialector) Name() string { return "mysql" }

func openUpsertDB(t *testing.T, rec gormlogger.Interface) *gorm.DB {
	t.Helper()
	cfg := &gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)}
	if rec != nil {
		cfg.Logger = rec
	}
	db, oerr := gorm.Open(sqlite.Open(":memory:"), cfg)
	if oerr != nil {
		t.Fatal(oerr)
	}
	if merr := db.AutoMigrate(&upsertRow{}, &upsertGlobal{}); merr != nil {
		t.Fatal(merr)
	}
	if rerr := Register(db); rerr != nil {
		t.Fatal(rerr)
	}
	return db
}

func seedUpsertRow(t *testing.T, db *gorm.DB, row upsertRow) upsertRow {
	t.Helper()
	if cerr := db.WithContext(WithoutScope(context.Background())).Create(&row).Error; cerr != nil {
		t.Fatalf("seed upsert row 失败: %v", cerr)
	}
	return row
}

func loadUpsertRow(t *testing.T, db *gorm.DB, id int64) upsertRow {
	t.Helper()
	var row upsertRow
	if qerr := db.WithContext(WithoutScope(context.Background())).Where("id = ?", id).First(&row).Error; qerr != nil {
		t.Fatalf("加载行 %d 失败: %v", id, qerr)
	}
	return row
}

func assertUpsertVictimUnchanged(t *testing.T, db *gorm.DB, want upsertRow) {
	t.Helper()
	if got := loadUpsertRow(t, db, want.ID); got != want {
		t.Fatalf("受害行被改写: got %+v want %+v", got, want)
	}
}

// assertUpsertGuardSQL 断言某条 upsert 的 DO UPDATE SET 之后渲染了 WHERE 且
// WHERE 段含 tenant_id 谓词。
func assertUpsertGuardSQL(t *testing.T, sqls []string) {
	t.Helper()
	for _, sql := range sqls {
		upper := strings.ToUpper(sql)
		idx := strings.Index(upper, "DO UPDATE SET")
		if idx < 0 {
			continue
		}
		tail := sql[idx:]
		wi := strings.Index(tail, " WHERE ")
		if wi < 0 || !strings.Contains(tail[wi:], "tenant_id") {
			t.Errorf("DO UPDATE SET 之后未注入租户谓词: %q", sql)
		}
		return
	}
	t.Errorf("未找到 DO UPDATE SET 语句: %q", sqls)
}

// #448 回归：Save 与 OnConflict upsert 的更新面必须受租户谓词约束——
// 拿到他租户主键既不能覆盖该行，也不能只改 tenant_id 归属后读走；本租户行
// 的 upsert、DoNothing、WithoutScope 逃生门照常。
func TestUpsertTenantGuardSQLite(t *testing.T) {
	rec := &tenantSQLRecorder{}
	db := openUpsertDB(t, rec)
	ctxA := NewContext(context.Background(), "acme")
	bg := WithoutScope(context.Background())

	newVictim := func(t *testing.T) upsertRow {
		t.Helper()
		return seedUpsertRow(t, db, upsertRow{TenantID: "globex", Note: "victim-data", Code: 5})
	}

	t.Run("对照_ModelUpdates不改写他租户行", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Model(&upsertRow{ID: victim.ID}).Updates(map[string]any{"note": "H"})
		if res.Error != nil {
			t.Fatalf("Updates 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("Updates 命中行数 = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("Save回退upsert_带他租户归属", func(t *testing.T) {
		victim := newVictim(t)
		rec.sqls = rec.sqls[:0]
		res := db.WithContext(ctxA).Save(&upsertRow{ID: victim.ID, TenantID: "globex", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("Save 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0（冲突行属他租户，DO UPDATE WHERE 应不成立）", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
		assertUpsertGuardSQL(t, rec.sqls)
	})

	t.Run("Save回退upsert_改归属为acme", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Save(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("Save 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("OnConflict_DoUpdates只改tenant_id", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"tenant_id"}),
		}).Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "attacker", Code: 99})
		if res.Error != nil {
			t.Fatalf("upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
		var got upsertRow
		if qerr := db.WithContext(ctxA).First(&got, victim.ID).Error; !errors.Is(qerr, gorm.ErrRecordNotFound) {
			t.Fatalf("acme 上下文不应读到他租户行: err=%v row=%+v", qerr, got)
		}
	})

	t.Run("OnConflict_UpdateAll", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("批量Create带UpdateAll", func(t *testing.T) {
		victim := newVictim(t)
		rows := []upsertRow{{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9}}
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{UpdateAll: true}).Create(&rows)
		if res.Error != nil {
			t.Fatalf("批量 upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("MapCreate带OnConflict", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Model(&upsertRow{}).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"note", "tenant_id"}),
		}).Create(map[string]any{"id": victim.ID, "tenant_id": "acme", "note": "H", "code": int64(9)})
		if res.Error != nil {
			t.Fatalf("map upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("OnConflict用户Where带Or不被OR化", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{
			UpdateAll: true,
			Where: clause.Where{Exprs: []clause.Expression{
				clause.Expr{SQL: "note = ? OR code = ?", Vars: []interface{}{"victim-data", 5}},
			}},
		}).Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 0 {
			t.Fatalf("RowsAffected = %d, want 0", res.RowsAffected)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("本租户行upsert照常", func(t *testing.T) {
		own := seedUpsertRow(t, db, upsertRow{TenantID: "acme", Note: "own", Code: 1})
		res := db.WithContext(ctxA).Save(&upsertRow{ID: own.ID, TenantID: "acme", Note: "updated", Code: 7})
		if res.Error != nil {
			t.Fatalf("Save 报错: %v", res.Error)
		}
		if res.RowsAffected != 1 {
			t.Fatalf("Save RowsAffected = %d, want 1", res.RowsAffected)
		}
		if got := loadUpsertRow(t, db, own.ID); got.Note != "updated" || got.Code != 7 || got.TenantID != "acme" {
			t.Fatalf("本租户行 Save 后状态异常: %+v", got)
		}
		res2 := db.WithContext(ctxA).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: own.ID, TenantID: "acme", Note: "again", Code: 8})
		if res2.Error != nil {
			t.Fatalf("UpdateAll 本租户行报错: %v", res2.Error)
		}
		if res2.RowsAffected != 1 {
			t.Fatalf("UpdateAll RowsAffected = %d, want 1", res2.RowsAffected)
		}
		if got := loadUpsertRow(t, db, own.ID); got.Note != "again" || got.Code != 8 || got.TenantID != "acme" {
			t.Fatalf("本租户行 UpdateAll 后状态异常: %+v", got)
		}
	})

	t.Run("DoNothing不改写既有行", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoNothing: true,
		}).Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("DoNothing 报错: %v", res.Error)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("WithoutScope放行upsert", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(bg).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: victim.ID, TenantID: "globex", Note: "ops", Code: 6})
		if res.Error != nil {
			t.Fatalf("WithoutScope upsert 报错: %v", res.Error)
		}
		if res.RowsAffected != 1 {
			t.Fatalf("WithoutScope RowsAffected = %d, want 1", res.RowsAffected)
		}
		if got := loadUpsertRow(t, db, victim.ID); got.Note != "ops" || got.Code != 6 {
			t.Fatalf("WithoutScope upsert 未生效: %+v", got)
		}
	})

	t.Run("Save新行正常插入", func(t *testing.T) {
		row := upsertRow{TenantID: "acme", Note: "new", Code: 1}
		res := db.WithContext(ctxA).Save(&row)
		if res.Error != nil {
			t.Fatalf("Save 新行报错: %v", res.Error)
		}
		if row.ID == 0 {
			t.Fatal("Save 新行未回填主键")
		}
		if got := loadUpsertRow(t, db, row.ID); got.TenantID != "acme" || got.Note != "new" {
			t.Fatalf("Save 新行状态异常: %+v", got)
		}
	})
}

// #448 MySQL 方言：ON DUPLICATE KEY UPDATE 语法无行级 WHERE，谓词注入静默
// 无效 ⇒ 带更新的 upsert 必须 fail-closed 返回 ErrUpsertUnsupported；
// DoNothing、普通 Create、无租户列的全局表与 WithoutScope 不受影响。
func TestUpsertTenantGuardMySQLFailClosed(t *testing.T) {
	db, oerr := gorm.Open(mysqlNameDialector{Dialector: sqlite.Open(":memory:")},
		&gorm.Config{Logger: gormlogger.Default.LogMode(gormlogger.Silent)})
	if oerr != nil {
		t.Fatal(oerr)
	}
	if db.Name() != "mysql" {
		t.Fatalf("方言名 = %q, want mysql", db.Name())
	}
	if merr := db.AutoMigrate(&upsertRow{}, &upsertGlobal{}); merr != nil {
		t.Fatal(merr)
	}
	if rerr := Register(db); rerr != nil {
		t.Fatal(rerr)
	}
	ctxA := NewContext(context.Background(), "acme")
	bg := WithoutScope(context.Background())

	newVictim := func(t *testing.T) upsertRow {
		t.Helper()
		return seedUpsertRow(t, db, upsertRow{TenantID: "globex", Note: "victim-data", Code: 5})
	}

	t.Run("Save回退upsert_fail-closed", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Save(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if !errors.Is(res.Error, ErrUpsertUnsupported) {
			t.Fatalf("Save 回退 upsert 应返回 ErrUpsertUnsupported, got %v", res.Error)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("UpdateAll_fail-closed", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if !errors.Is(res.Error, ErrUpsertUnsupported) {
			t.Fatalf("UpdateAll 应返回 ErrUpsertUnsupported, got %v", res.Error)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("DoUpdates_fail-closed", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoUpdates: clause.AssignmentColumns([]string{"note"}),
		}).Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if !errors.Is(res.Error, ErrUpsertUnsupported) {
			t.Fatalf("DoUpdates 应返回 ErrUpsertUnsupported, got %v", res.Error)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("DoNothing不受影响", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "id"}},
			DoNothing: true,
		}).Create(&upsertRow{ID: victim.ID, TenantID: "acme", Note: "H", Code: 9})
		if res.Error != nil {
			t.Fatalf("DoNothing 不应报错: %v", res.Error)
		}
		assertUpsertVictimUnchanged(t, db, victim)
	})

	t.Run("普通Create不受影响", func(t *testing.T) {
		row := upsertRow{TenantID: "acme", Note: "plain", Code: 1}
		res := db.WithContext(ctxA).Create(&row)
		if res.Error != nil {
			t.Fatalf("普通 Create 报错: %v", res.Error)
		}
		if got := loadUpsertRow(t, db, row.ID); got.TenantID != "acme" {
			t.Fatalf("普通 Create 结果异常: %+v", got)
		}
	})

	t.Run("WithoutScope放行", func(t *testing.T) {
		victim := newVictim(t)
		res := db.WithContext(bg).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: victim.ID, TenantID: "globex", Note: "ops", Code: 6})
		if res.Error != nil {
			t.Fatalf("WithoutScope upsert 不应报错: %v", res.Error)
		}
		if got := loadUpsertRow(t, db, victim.ID); got.Note != "ops" {
			t.Fatalf("WithoutScope upsert 未生效: %+v", got)
		}
	})

	t.Run("全局表不受影响", func(t *testing.T) {
		g := upsertGlobal{ID: 1, Name: "g1"}
		if cerr := db.WithContext(bg).Create(&g).Error; cerr != nil {
			t.Fatalf("seed 全局表失败: %v", cerr)
		}
		res := db.WithContext(ctxA).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertGlobal{ID: g.ID, Name: "g2"})
		if res.Error != nil {
			t.Fatalf("全局表 UpdateAll 不应报错: %v", res.Error)
		}
	})

	t.Run("无租户ctx仍报ErrNoTenant", func(t *testing.T) {
		res := db.WithContext(context.Background()).Clauses(clause.OnConflict{UpdateAll: true}).
			Create(&upsertRow{ID: 999, TenantID: "acme", Note: "H", Code: 9})
		if !errors.Is(res.Error, ErrNoTenant) {
			t.Fatalf("无租户 ctx 应报 ErrNoTenant, got %v", res.Error)
		}
	})
}
