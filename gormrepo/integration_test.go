// integration_test.go —— 真实 MySQL / PostgreSQL 的仓储批量写入集成测试。
//
// BatchCreate 走 GORM CreateInBatches；唯一键冲突经 wrapUniqueViolation
// 映射到 crud.ErrDuplicateKey，判据依赖真实驱动的错误码（mysql 1062 /
// pg SQLSTATE 23505），sqlite 单测与 DryRun 都覆盖不到。env 门控与根包
// integration_test.go 同口径：GORMX_TEST_MYSQL_DSN / GORMX_TEST_PG_DSN
// 各自非空才跑，缺失 t.Skip；测试自行 DROP TABLE IF EXISTS 清理。
package gormrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/oekit/gormx/crud"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// itBatchUser 用字符串主键：本测试只验 BatchCreate 的多行 INSERT 与唯一冲突
// 映射，不需要自增列。字符串主键同时避免在 PG 上创建 serial 序列——根包
// RepairSequences 会枚举全库序列；虽然它已对并发 DDL 下「枚举后表被 DROP」
// 做 42P01 跳过（尽力而为），测试仍不共享序列面，保持包间并行的独立性。
type itBatchUser struct {
	ID    string `gorm:"primaryKey;size:36"`
	Name  string `gorm:"size:64;not null"`
	Email string `gorm:"size:128;not null;uniqueIndex:uk_gormx_it_repo_batch_email"`
}

func (itBatchUser) TableName() string { return "gormx_it_repo_batch" }

// TestBatchCreate_LiveMySQL 真实 MySQL：批量插入 + 唯一冲突映射。
func TestBatchCreate_LiveMySQL(t *testing.T) {
	testBatchCreateLive(t, "mysql", "GORMX_TEST_MYSQL_DSN",
		func(dsn string) gorm.Dialector { return mysql.Open(dsn) })
}

// TestBatchCreate_LivePostgres 真实 PostgreSQL：批量插入 + 唯一冲突映射。
func TestBatchCreate_LivePostgres(t *testing.T) {
	testBatchCreateLive(t, "postgres", "GORMX_TEST_PG_DSN",
		func(dsn string) gorm.Dialector { return postgres.Open(dsn) })
}

// testBatchCreateLive 是两方言共用的集成路径：env 门控 -> 建表 -> 批量插入
// -> 批量唯一冲突。DSN 已设置却连不上是环境错误，必须 fail 而不是 Skip。
func testBatchCreateLive(t *testing.T, dialect, envVar string, open func(string) gorm.Dialector) {
	t.Helper()
	dsn := os.Getenv(envVar)
	if dsn == "" {
		t.Skipf("%s 未设置（%s 集成专用）", envVar, dialect)
	}
	db := openRepoIntegrationDB(t, dialect, envVar, dsn, open)

	const table = "gormx_it_repo_batch"
	if err := db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
		t.Fatalf("drop table %s: %v", table, err)
	}
	t.Cleanup(func() {
		if err := db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
			t.Logf("cleanup drop table %s: %v", table, err)
		}
	})
	if err := db.AutoMigrate(&itBatchUser{}); err != nil {
		t.Fatalf("AutoMigrate %s: %v", table, err)
	}

	repo := NewGormRepository[itBatchUser, string](db)
	ctx := context.Background()

	entities := make([]*itBatchUser, 20)
	for i := range entities {
		entities[i] = &itBatchUser{
			ID:    fmt.Sprintf("user-%02d", i),
			Name:  fmt.Sprintf("user-%02d", i),
			Email: fmt.Sprintf("u%02d@example.com", i),
		}
	}
	if err := repo.BatchCreate(ctx, entities, 7); err != nil {
		t.Fatalf("BatchCreate: %v", err)
	}
	for i, entity := range entities {
		if entity.ID == "" {
			t.Fatalf("第 %d 个实体批量插入后主键为空", i)
		}
	}
	var count int64
	if err := db.Model(&itBatchUser{}).Count(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != int64(len(entities)) {
		t.Fatalf("批量插入后行数 = %d, want %d", count, len(entities))
	}

	// 批量内唯一键冲突必须映射为 crud.ErrDuplicateKey（真实驱动错误码）。
	dup := []*itBatchUser{
		{ID: "dup-a", Name: "dup-a", Email: "dup@example.com"},
		{ID: "dup-b", Name: "dup-b", Email: "dup@example.com"},
	}
	err := repo.BatchCreate(ctx, dup, 0)
	if err == nil {
		t.Fatal("批量内重复唯一键必须报错")
	}
	if !errors.Is(err, crud.ErrDuplicateKey) {
		t.Fatalf("BatchCreate 唯一冲突应映射为 crud.ErrDuplicateKey, got %v", err)
	}

	// #345：SkipDefaultTransaction=true 下跨批次插入，第 2 批冲突必须整批回滚（0 新增行）。
	noDefaultTxDB := db.Session(&gorm.Session{SkipDefaultTransaction: true})
	noDefaultTxRepo := NewGormRepository[itBatchUser, string](noDefaultTxDB)
	crossBatch := []*itBatchUser{
		{ID: "cb-1", Name: "cb-1", Email: "cb1@example.com"},
		{ID: "cb-2", Name: "cb-2", Email: "cb2@example.com"},
		{ID: "cb-3", Name: "cb-3", Email: "cb1@example.com"}, // 第 2 批与第 1 批冲突
		{ID: "cb-4", Name: "cb-4", Email: "cb4@example.com"},
	}
	err = noDefaultTxRepo.BatchCreate(ctx, crossBatch, 2)
	if !errors.Is(err, crud.ErrDuplicateKey) {
		t.Fatalf("SkipDefaultTransaction BatchCreate err = %v, want crud.ErrDuplicateKey", err)
	}
	var cbCount int64
	if err := db.Model(&itBatchUser{}).Where("id LIKE ?", "cb-%").Count(&cbCount).Error; err != nil {
		t.Fatalf("count cb rows: %v", err)
	}
	if cbCount != 0 {
		t.Fatalf("SkipDefaultTransaction=true 下跨批次失败必须整批回滚，got %d rows persisted", cbCount)
	}

	// #343 / #344：真库 FOR UPDATE 下 SetAfterUpdateTx 写同行不自阻塞且错误整体回滚；
	// SetAfterDeleteTx 报错整体回滚。
	type itReq struct{ Name string }
	svc := crud.NewBaseService[itBatchUser, string, itReq, itReq](repo).
		SetUpdateEntity(func(e *itBatchUser, r *itReq) { e.Name = r.Name })

	updateHookErr := errors.New("live tx update rollback")
	svc.SetAfterUpdateTx(func(ctx context.Context, entity *itBatchUser, txRepo crud.Repository[itBatchUser, string]) error {
		inTx, getErr := txRepo.GetByID(ctx, entity.ID)
		if getErr != nil {
			return getErr
		}
		if inTx.Name != "updated-in-tx" {
			return fmt.Errorf("in-tx Name = %q, want updated-in-tx", inTx.Name)
		}
		// 真 MySQL/PG 下对 FOR UPDATE 锁定行再次更新：同一 tx 句柄不得自阻塞
		if _, updErr := txRepo.UpdateFields(ctx, entity.ID, map[string]any{"name": "hook-touched"}); updErr != nil {
			return updErr
		}
		return updateHookErr
	})
	if _, updErr := svc.Update(ctx, "user-00", &itReq{Name: "updated-in-tx"}); !errors.Is(updErr, updateHookErr) {
		t.Fatalf("live Update err = %v, want %v", updErr, updateHookErr)
	}
	reloaded, getErr := repo.GetByID(ctx, "user-00")
	if getErr != nil || reloaded.Name != "user-00" {
		t.Fatalf("live Update 回滚后 user-00 应保持原值，got %+v err=%v", reloaded, getErr)
	}

	deleteHookErr := errors.New("live tx delete rollback")
	svc.SetAfterDeleteTx(func(ctx context.Context, id string, txRepo crud.Repository[itBatchUser, string]) error {
		if _, gErr := txRepo.GetByID(ctx, id); !errors.Is(gErr, crud.ErrNotFound) {
			return fmt.Errorf("in-tx afterDelete expected ErrNotFound, got %v", gErr)
		}
		return deleteHookErr
	})
	if delErr := svc.Delete(ctx, "user-00"); !errors.Is(delErr, deleteHookErr) {
		t.Fatalf("live Delete err = %v, want %v", delErr, deleteHookErr)
	}
	if _, gErr := repo.GetByID(ctx, "user-00"); gErr != nil {
		t.Fatalf("live Delete 钩子报错后 user-00 必须回滚恢复，got err=%v", gErr)
	}
}

// openRepoIntegrationDB 打开活体连接并轮询 Ping（service/容器刚起时仍可
// 等待，最多 60s）。
func openRepoIntegrationDB(t *testing.T, dialect, envVar, dsn string, open func(string) gorm.Dialector) *gorm.DB {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for {
		db, err := gorm.Open(open(dsn), &gorm.Config{
			Logger: logger.Default.LogMode(logger.Silent),
		})
		if err == nil {
			sqlDB, dbErr := db.DB()
			if dbErr == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
				pingErr := sqlDB.PingContext(ctx)
				cancel()
				if pingErr == nil {
					t.Cleanup(func() { _ = sqlDB.Close() })
					return db
				}
				lastErr = pingErr
				_ = sqlDB.Close()
			} else {
				lastErr = dbErr
			}
		} else {
			lastErr = err
		}
		if time.Now().After(deadline) {
			t.Fatalf("连接 %s 失败（%s 已设置，不能跳过）: %v", dialect, envVar, lastErr)
		}
		time.Sleep(500 * time.Millisecond)
	}
}
