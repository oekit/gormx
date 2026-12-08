// integration_test.go —— 真实 MySQL / PostgreSQL 活体集成测试（env-gated）。
//
// 背景：本仓单测以 sqlite 为主，MySQL/PG 方言此前只覆盖到 DryRun 的 SQL 文本；
// 唯一 PG 活体测试 TestRepairSequences_LivePG 被 GORMX_TEST_PG_DSN 门控且 CI
// 从不设置。本文件把「DryRun 验不了」的路径钉在真实数据库上：
//
//   - sequences / AUTO_INCREMENT：PG 显式 ID 灌入后必须 setval 修复；MySQL 无
//     序列概念（RepairSequences 必须显式报不支持），AUTO_INCREMENT 在显式 ID
//     之后自行抬高——两者正是必须真库才看得见的方言差异；
//   - IntSoftDelete：真实驱动扫描 deleted 列、Alive/Removed 过滤、
//     DELETE→UPDATE 重写与已删行不可更新；
//   - 事务提交/回滚 + 嵌套事务（SAVEPOINT，两方言真实行为）；
//   - CreateInBatches 批量插入（PG RETURNING vs MySQL LastInsertId）与唯一键
//     冲突的驱动类型化判据（mysql 1062 / pg SQLSTATE 23505）；
//   - 日期表达式（DATE_SUB / make_interval / DATE_FORMAT / to_char）真实执行。
//
// 门控：GORMX_TEST_MYSQL_DSN / GORMX_TEST_PG_DSN 各自非空才跑，缺失 t.Skip；
// 每个测试自行 DROP TABLE IF EXISTS 清理，可重复执行。现有
// TestRepairSequences_LivePG 的 env 名保持不动。
package gormx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// itBackend 是方言矩阵的一格：独立 env 门控 + 独立 dialector。
type itBackend struct {
	name   string
	envVar string
	open   func(dsn string) gorm.Dialector
}

var (
	itMySQL = itBackend{
		name:   "mysql",
		envVar: "GORMX_TEST_MYSQL_DSN",
		open:   func(dsn string) gorm.Dialector { return gormmysql.Open(dsn) },
	}
	itPostgres = itBackend{
		name:   "postgres",
		envVar: "GORMX_TEST_PG_DSN",
		open:   func(dsn string) gorm.Dialector { return postgres.Open(dsn) },
	}
)

// itBackends 返回轮询矩阵（顺序固定，便于日志定位）。
func itBackends() []itBackend { return []itBackend{itMySQL, itPostgres} }

// itEachBackend 按方言矩阵轮询：每个后端独立 env 门控，缺失只 Skip 该后端，
// 另一个后端照常跑。DSN 已设置却连不上是环境错误，必须 fail 而不是 Skip。
func itEachBackend(t *testing.T, fn func(t *testing.T, backend itBackend, db *gorm.DB)) {
	t.Helper()
	for _, backend := range itBackends() {
		t.Run(backend.name, func(t *testing.T) {
			dsn := os.Getenv(backend.envVar)
			if dsn == "" {
				t.Skipf("%s 未设置（真实 %s 集成专用）", backend.envVar, backend.name)
			}
			db := itOpen(t, backend, dsn)
			fn(t, backend, db)
		})
	}
}

// itOpen 打开活体连接并轮询 Ping（service/容器刚起时仍可等待，最多 60s）。
func itOpen(t *testing.T, backend itBackend, dsn string) *gorm.DB {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	var lastErr error
	for {
		db, err := gorm.Open(backend.open(dsn), &gorm.Config{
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
			t.Fatalf("连接 %s 失败（%s 已设置，不能跳过）: %v", backend.name, backend.envVar, lastErr)
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// itResetTable 先 DROP 再 AutoMigrate，并在测试结束再 DROP：每个测试独立、
// 可重复执行（失败的残留也会被下次运行清掉）。
func itResetTable(t *testing.T, db *gorm.DB, model any, table string) {
	t.Helper()
	itDropTable(t, db, table)
	if err := db.AutoMigrate(model); err != nil {
		t.Fatalf("AutoMigrate %s: %v", table, err)
	}
	t.Cleanup(func() { itDropTable(t, db, table) })
}

func itDropTable(t *testing.T, db *gorm.DB, table string) {
	t.Helper()
	if err := db.Exec("DROP TABLE IF EXISTS " + table).Error; err != nil {
		t.Fatalf("drop table %s: %v", table, err)
	}
}

func itMustExec(t *testing.T, db *gorm.DB, sql string) {
	t.Helper()
	if err := db.Exec(sql).Error; err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

func itCount(t *testing.T, db *gorm.DB, model any) int64 {
	t.Helper()
	var n int64
	if err := db.Model(model).Count(&n).Error; err != nil {
		t.Fatalf("count %T: %v", model, err)
	}
	return n
}

func itListContains(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

// itSeqRow 的 ID 为自增主键：PG 上 AutoMigrate 产出 bigserial（RepairSequences
// 要靠 pg_depend 找到的正是这类序列），MySQL 上产出 AUTO_INCREMENT。
type itSeqRow struct {
	ID   uint64 `gorm:"primaryKey;autoIncrement"`
	Note string `gorm:"size:64;not null;default:''"`
}

func (itSeqRow) TableName() string { return "gormx_it_seq" }

type itSoftDeleteRow struct {
	ID      int64         `gorm:"primaryKey;autoIncrement"`
	Name    string        `gorm:"size:64;not null"`
	Deleted IntSoftDelete `gorm:"column:deleted;softDelete;default:0"`
}

func (itSoftDeleteRow) TableName() string { return "gormx_it_softdelete" }

type itTxRow struct {
	ID   int64  `gorm:"primaryKey;autoIncrement"`
	Name string `gorm:"size:64;not null"`
}

func (itTxRow) TableName() string { return "gormx_it_tx" }

type itBatchRow struct {
	ID   int64  `gorm:"primaryKey;autoIncrement"`
	Name string `gorm:"size:64;not null;uniqueIndex:uk_gormx_it_batch_name"`
}

func (itBatchRow) TableName() string { return "gormx_it_batch" }

type itDateRow struct {
	ID        int64     `gorm:"primaryKey;autoIncrement"`
	CreatedAt time.Time `gorm:"not null"`
}

func (itDateRow) TableName() string { return "gormx_it_dates" }

// TestIntegrationSequences_Postgres 真实 PG：GORM AutoMigrate 的 bigserial
// 序列先经健康路径（零修复），再复刻「显式 ID 灌入 + 序列压回低位」事故形态，
// 验证 setval(max+1, false) 的精确语义与幂等性。
func TestIntegrationSequences_Postgres(t *testing.T) {
	dsn := os.Getenv(itPostgres.envVar)
	if dsn == "" {
		t.Skip("GORMX_TEST_PG_DSN 未设置（PG 集成专用）")
	}
	ctx := context.Background()
	db := itOpen(t, itPostgres, dsn)
	itResetTable(t, db, &itSeqRow{}, "gormx_it_seq")

	if got := db.Name(); got != "postgres" {
		t.Fatalf("dialector name = %q, want postgres", got)
	}

	// 健康序列：正常自增插入后 RepairSequences 必须零动作。
	for i := 0; i < 3; i++ {
		if err := db.WithContext(ctx).Create(&itSeqRow{Note: fmt.Sprintf("normal-%d", i)}).Error; err != nil {
			t.Fatalf("create normal row %d: %v", i, err)
		}
	}
	repaired, err := RepairSequences(ctx, db)
	if err != nil {
		t.Fatalf("RepairSequences (healthy): %v", err)
	}
	if itListContains(repaired, "gormx_it_seq") {
		t.Fatalf("健康序列不应被修复: %v", repaired)
	}

	// 事故复刻：显式 ID 不走序列，再把序列压回低位。
	itMustExec(t, db, `INSERT INTO gormx_it_seq (id, note) VALUES (101, 'explicit'), (102, 'explicit')`)
	itMustExec(t, db, `SELECT setval('gormx_it_seq_id_seq', 1, false)`)

	repaired, err = RepairSequences(ctx, db)
	if err != nil {
		t.Fatalf("RepairSequences (lagging): %v", err)
	}
	if !itListContains(repaired, "gormx_it_seq") {
		t.Fatalf("序列落后于 max(id) 时必须修复 gormx_it_seq, got %v", repaired)
	}

	// setval(max+1, false) 的精确语义：下一个 nextval 恰好发 max+1。
	row := &itSeqRow{Note: "after-repair"}
	if cerr := db.WithContext(ctx).Create(row).Error; cerr != nil {
		t.Fatalf("create after repair: %v", cerr)
	}
	if row.ID != 103 {
		t.Fatalf("修复后首个自增 id 应为 103 (max=102 + 1), got %d", row.ID)
	}

	// 幂等：二次运行零修复。
	again, err := RepairSequences(ctx, db)
	if err != nil {
		t.Fatalf("RepairSequences (idempotent): %v", err)
	}
	if itListContains(again, "gormx_it_seq") {
		t.Fatalf("二次运行不应再修复 gormx_it_seq: %v", again)
	}
}

// staleSeqCatalog 把 list 固定为 DDL 之前抓取的快照，其余操作走真实 PG：
// 复刻「枚举快照之后其他会话 DROP 表/序列」的竞态窗口（公开的
// RepairSequences 会重新枚举，看不到已消失的序列，无法钉住跳过路径）。
type staleSeqCatalog struct {
	seqCatalog
	pairs []seqPair
}

func (c staleSeqCatalog) list(context.Context) ([]seqPair, error) { return c.pairs, nil }

// TestIntegrationSequences_PostgresConcurrentDDL 真实 PG 并发 DDL 容错：
// 先建三表三序列并抓枚举快照，再分别模拟「表+序列一起 DROP」（读序列时报
// 42P01）与「序列存活、归属表 DROP」（读 max 时报 42P01）；修复内核必须
// 跳过两类已消失序列、照常修复存活序列，且不整批失败。
func TestIntegrationSequences_PostgresConcurrentDDL(t *testing.T) {
	dsn := os.Getenv(itPostgres.envVar)
	if dsn == "" {
		t.Skip("GORMX_TEST_PG_DSN 未设置（PG 集成专用）")
	}
	ctx := context.Background()
	db := itOpen(t, itPostgres, dsn)

	const (
		aliveTable   = "gormx_it_seq_race_alive"
		droppedTable = "gormx_it_seq_race_dropped"
		orphanTable  = "gormx_it_seq_race_orphan"
		orphanSeq    = "gormx_it_seq_race_orphan_id_seq"
	)
	for _, tbl := range []string{aliveTable, droppedTable, orphanTable} {
		itDropTable(t, db, tbl)
	}
	itMustExec(t, db, "DROP SEQUENCE IF EXISTS "+orphanSeq)
	t.Cleanup(func() {
		for _, tbl := range []string{aliveTable, droppedTable, orphanTable} {
			itDropTable(t, db, tbl)
		}
		itMustExec(t, db, "DROP SEQUENCE IF EXISTS "+orphanSeq)
	})

	// 显式 ID 灌入 + 序列压回低位：三表都是「待修复」形态。
	for _, tbl := range []string{aliveTable, droppedTable, orphanTable} {
		itMustExec(t, db, fmt.Sprintf(
			`CREATE TABLE %s (id bigserial PRIMARY KEY, note text)`, tbl))
		itMustExec(t, db, fmt.Sprintf(
			`INSERT INTO %s (id, note) VALUES (101, 'explicit')`, tbl))
		itMustExec(t, db, fmt.Sprintf(
			`SELECT setval('%s_id_seq', 1, false)`, tbl))
	}

	// 枚举快照（竞态窗口的起点）：只保留本测试的三张表。
	allPairs, err := pgSeqCatalog{db: db}.list(ctx)
	if err != nil {
		t.Fatalf("list sequences: %v", err)
	}
	var pairs []seqPair
	for _, p := range allPairs {
		switch p.Table {
		case aliveTable, droppedTable, orphanTable:
			pairs = append(pairs, p)
		}
	}
	if len(pairs) != 3 {
		t.Fatalf("枚举快照应含 3 个序列, got %v", pairs)
	}

	// 枚举之后的并发 DDL：
	//   1) droppedTable 连归属序列一起消失 → 读序列 last_value 报 42P01；
	//   2) orphanTable 先解除序列归属再 DROP 表 → 序列仍在、归属表消失，
	//      读 max(id) 报 42P01（覆盖第二个跳过点）。
	itMustExec(t, db, "DROP TABLE "+droppedTable)
	itMustExec(t, db, "ALTER SEQUENCE "+orphanSeq+" OWNED BY NONE")
	itMustExec(t, db, "DROP TABLE "+orphanTable)

	repaired, err := repairSequences(ctx,
		staleSeqCatalog{seqCatalog: pgSeqCatalog{db: db}, pairs: pairs})
	if err != nil {
		t.Fatalf("并发 DDL 下应跳过已消失序列而不是整批失败: %v", err)
	}
	if len(repaired) != 1 || repaired[0] != aliveTable {
		t.Fatalf("repaired = %v, want 仅 [%s]（已消失的不得计入）", repaired, aliveTable)
	}

	// 存活序列确实被修好：下一自增 id 恰好是 max+1。
	var id int64
	if err := db.WithContext(ctx).Raw(fmt.Sprintf(
		`INSERT INTO %s (note) VALUES ('after-repair') RETURNING id`, aliveTable)).
		Scan(&id).Error; err != nil {
		t.Fatalf("修复后插入失败: %v", err)
	}
	if id != 102 {
		t.Fatalf("修复后首个自增 id 应为 102（显式 101 + 1）, got %d", id)
	}
}

// TestIntegrationSequences_MySQL 真实 MySQL：无序列概念，RepairSequences
// 必须显式报 ErrSequenceRepairUnsupported（不是静默成功）；且 AUTO_INCREMENT
// 在显式 ID 灌入后自行抬高到 max+1——与 PG 的「序列停在低位」相反。
func TestIntegrationSequences_MySQL(t *testing.T) {
	dsn := os.Getenv(itMySQL.envVar)
	if dsn == "" {
		t.Skip("GORMX_TEST_MYSQL_DSN 未设置（MySQL 集成专用）")
	}
	ctx := context.Background()
	db := itOpen(t, itMySQL, dsn)
	itResetTable(t, db, &itSeqRow{}, "gormx_it_seq")

	if got := db.Name(); got != "mysql" {
		t.Fatalf("dialector name = %q, want mysql", got)
	}
	if repaired, err := RepairSequences(ctx, db); !errors.Is(err, ErrSequenceRepairUnsupported) {
		t.Fatalf("真实 MySQL 上 RepairSequences 应返回 ErrSequenceRepairUnsupported, got repaired=%v err=%v",
			repaired, err)
	}

	itMustExec(t, db, `INSERT INTO gormx_it_seq (id, note) VALUES (101, 'explicit'), (102, 'explicit')`)
	row := &itSeqRow{Note: "after-explicit"}
	if err := db.WithContext(ctx).Create(row).Error; err != nil {
		t.Fatalf("create after explicit IDs: %v", err)
	}
	if row.ID != 103 {
		t.Fatalf("MySQL AUTO_INCREMENT 应自行抬到 103（显式 101/102 之后），got %d", row.ID)
	}
}

// TestIntegrationIntSoftDelete 两方言真实执行：Alive/Removed 过滤、
// DELETE→UPDATE 重写、已删行不可被普通 Update 命中。
func TestIntegrationIntSoftDelete(t *testing.T) {
	itEachBackend(t, func(t *testing.T, backend itBackend, db *gorm.DB) {
		itResetTable(t, db, &itSoftDeleteRow{}, "gormx_it_softdelete")

		alive := &itSoftDeleteRow{Name: "alive"}
		if err := db.Create(alive).Error; err != nil {
			t.Fatalf("create alive: %v", err)
		}
		removed := &itSoftDeleteRow{Name: "removed", Deleted: IntSoftDeleteRemoved}
		if err := db.Create(removed).Error; err != nil {
			t.Fatalf("create removed: %v", err)
		}

		// 真实驱动回读 deleted 列（类型由方言决定），必须精确得到 0。
		var aliveDeleted int64
		if err := db.Raw("SELECT deleted FROM gormx_it_softdelete WHERE id = ?", alive.ID).
			Scan(&aliveDeleted).Error; err != nil {
			t.Fatalf("scan deleted: %v", err)
		}
		if aliveDeleted != int64(IntSoftDeleteAlive) {
			t.Fatalf("alive row deleted = %d, want %d", aliveDeleted, IntSoftDeleteAlive)
		}

		// 默认 scope 只返回 Alive；Unscoped 才能看到 Removed。
		var scoped []itSoftDeleteRow
		if err := db.Order("id").Find(&scoped).Error; err != nil {
			t.Fatalf("scoped find: %v", err)
		}
		if len(scoped) != 1 || scoped[0].ID != alive.ID {
			t.Fatalf("scoped find = %+v, want only alive row %d", scoped, alive.ID)
		}
		var all []itSoftDeleteRow
		if err := db.Unscoped().Order("id").Find(&all).Error; err != nil {
			t.Fatalf("unscoped find: %v", err)
		}
		if len(all) != 2 {
			t.Fatalf("unscoped find got %d rows, want 2", len(all))
		}
		var removedBack itSoftDeleteRow
		for _, r := range all {
			if r.ID == removed.ID {
				removedBack = r
			}
		}
		if removedBack.Deleted != IntSoftDeleteRemoved {
			t.Fatalf("removed row 回读 deleted = %v, want %v", removedBack.Deleted, IntSoftDeleteRemoved)
		}

		// Delete 必须改写成 UPDATE deleted=1：物理行数不变。
		res := db.Delete(&itSoftDeleteRow{ID: alive.ID})
		if res.Error != nil {
			t.Fatalf("soft delete: %v", res.Error)
		}
		if res.RowsAffected != 1 {
			t.Fatalf("soft delete rows affected = %d, want 1", res.RowsAffected)
		}
		var physical int64
		if err := db.Unscoped().Model(&itSoftDeleteRow{}).Count(&physical).Error; err != nil {
			t.Fatalf("unscoped count: %v", err)
		}
		if physical != 2 {
			t.Fatalf("soft delete 后物理行数 = %d, want 2（不得真删行）", physical)
		}
		if got := itCount(t, db, &itSoftDeleteRow{}); got != 0 {
			t.Fatalf("默认 scope 应过滤全部已删行, got %d", got)
		}

		// Update 子句同样带 deleted=0：已删行不得被普通 Update 命中。
		upd := db.Model(&itSoftDeleteRow{}).Where("id = ?", alive.ID).Update("name", "resurrected")
		if upd.Error != nil {
			t.Fatalf("update removed row: %v", upd.Error)
		}
		if upd.RowsAffected != 0 {
			t.Fatalf("已删行被普通 Update 命中: rows affected = %d", upd.RowsAffected)
		}
	})
}

// TestIntegrationTransactions 两方言真实提交/回滚，含事务内驱动错误的回滚。
func TestIntegrationTransactions(t *testing.T) {
	itEachBackend(t, func(t *testing.T, backend itBackend, db *gorm.DB) {
		itResetTable(t, db, &itTxRow{}, "gormx_it_tx")
		ctx := context.Background()

		// 提交：函数返回 nil，行落库。
		if err := InTransactionContext(ctx, db, func(tx *gorm.DB) error {
			return tx.Create(&itTxRow{Name: "committed"}).Error
		}); err != nil {
			t.Fatalf("commit tx: %v", err)
		}
		if got := itCount(t, db, &itTxRow{}); got != 1 {
			t.Fatalf("commit 后行数 = %d, want 1", got)
		}

		// 回滚：函数返回哨兵错误，行不落库。
		sentinel := errors.New("it rollback")
		err := InTransactionContext(ctx, db, func(tx *gorm.DB) error {
			if err := tx.Create(&itTxRow{Name: "rolled-back"}).Error; err != nil {
				return err
			}
			return sentinel
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("rollback err = %v, want sentinel", err)
		}
		if got := itCount(t, db, &itTxRow{}); got != 1 {
			t.Fatalf("rollback 后行数 = %d, want 1", got)
		}

		// 事务内驱动错误（主键冲突）也必须整体回滚。
		if seedErr := db.WithContext(ctx).Create(&itTxRow{ID: 500, Name: "existing"}).Error; seedErr != nil {
			t.Fatalf("seed existing: %v", seedErr)
		}
		err = InTransactionContext(ctx, db, func(tx *gorm.DB) error {
			if cerr := tx.Create(&itTxRow{Name: "tx-ok"}).Error; cerr != nil {
				return cerr
			}
			return tx.Create(&itTxRow{ID: 500, Name: "duplicate-pk"}).Error
		})
		if err == nil {
			t.Fatal("事务内主键冲突必须报错")
		}
		if got := itCount(t, db, &itTxRow{}); got != 2 {
			t.Fatalf("驱动错误回滚后行数 = %d, want 2", got)
		}
	})
}

// TestIntegrationNestedTransactions 两方言真实 SAVEPOINT 语义：
// 内层成功 + 外层回滚 → 全回滚；内层回滚 + 外层提交 → 只保留外层。
func TestIntegrationNestedTransactions(t *testing.T) {
	itEachBackend(t, func(t *testing.T, backend itBackend, db *gorm.DB) {
		itResetTable(t, db, &itTxRow{}, "gormx_it_tx")
		ctx := context.Background()

		// 内层提交 + 外层提交 → 两行都在。
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&itTxRow{Name: "outer-commit"}).Error; err != nil {
				return err
			}
			return tx.Transaction(func(itx *gorm.DB) error {
				return itx.Create(&itTxRow{Name: "inner-commit"}).Error
			})
		}); err != nil {
			t.Fatalf("nested commit: %v", err)
		}
		if got := itCount(t, db, &itTxRow{}); got != 2 {
			t.Fatalf("nested commit 后行数 = %d, want 2", got)
		}

		// 内层提交后外层回滚 → 两行都不在。
		outerSentinel := errors.New("outer rollback")
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&itTxRow{Name: "outer-rollback"}).Error; err != nil {
				return err
			}
			if err := tx.Transaction(func(itx *gorm.DB) error {
				return itx.Create(&itTxRow{Name: "inner-in-outer-rollback"}).Error
			}); err != nil {
				return err
			}
			return outerSentinel
		})
		if !errors.Is(err, outerSentinel) {
			t.Fatalf("outer rollback err = %v, want sentinel", err)
		}
		if got := itCount(t, db, &itTxRow{}); got != 2 {
			t.Fatalf("外层回滚后行数 = %d, want 2", got)
		}

		// 内层回滚后外层继续提交 → 只保留外层行。
		innerSentinel := errors.New("inner rollback")
		if err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			if err := tx.Create(&itTxRow{Name: "outer-survives"}).Error; err != nil {
				return err
			}
			ierr := tx.Transaction(func(itx *gorm.DB) error {
				if err := itx.Create(&itTxRow{Name: "inner-rolled-back"}).Error; err != nil {
					return err
				}
				return innerSentinel
			})
			if !errors.Is(ierr, innerSentinel) {
				return ierr
			}
			return nil
		}); err != nil {
			t.Fatalf("inner rollback: %v", err)
		}
		if got := itCount(t, db, &itTxRow{}); got != 3 {
			t.Fatalf("内层回滚后行数 = %d, want 3", got)
		}
		var names []string
		if err := db.WithContext(ctx).Model(&itTxRow{}).Order("id").Pluck("name", &names).Error; err != nil {
			t.Fatalf("pluck names: %v", err)
		}
		for _, name := range names {
			if name == "inner-rolled-back" {
				t.Fatalf("内层回滚的行不应提交: %v", names)
			}
		}
	})
}

// TestIntegrationBatchInsert 两方言真实批量插入（PG 走 RETURNING 回填 ID，
// MySQL 走 LastInsertId 按批推算），并验证唯一键冲突的驱动类型化判据。
func TestIntegrationBatchInsert(t *testing.T) {
	itEachBackend(t, func(t *testing.T, backend itBackend, db *gorm.DB) {
		itResetTable(t, db, &itBatchRow{}, "gormx_it_batch")
		ctx := context.Background()

		rows := make([]itBatchRow, 25)
		for i := range rows {
			rows[i] = itBatchRow{Name: fmt.Sprintf("batch-%02d", i)}
		}
		if err := db.WithContext(ctx).CreateInBatches(&rows, 10).Error; err != nil {
			t.Fatalf("CreateInBatches: %v", err)
		}
		if got := itCount(t, db, &itBatchRow{}); got != 25 {
			t.Fatalf("批量插入后行数 = %d, want 25", got)
		}
		ids := make(map[int64]struct{}, len(rows))
		for i := range rows {
			if rows[i].ID == 0 {
				t.Fatalf("第 %d 行批量插入后 ID 未回填", i)
			}
			ids[rows[i].ID] = struct{}{}
		}
		if len(ids) != 25 {
			t.Fatalf("批量插入回填的 ID 有重复: %d 个唯一值", len(ids))
		}

		// 唯一键冲突必须命中 IsUniqueViolation 的类型化判据（不是文案）。
		err := db.WithContext(ctx).Create(&itBatchRow{Name: "batch-00"}).Error
		if err == nil {
			t.Fatal("重复唯一键必须报错")
		}
		if !IsUniqueViolation(err) {
			t.Fatalf("IsUniqueViolation(%v) = false", err)
		}
		switch backend.name {
		case "mysql":
			var myErr *gomysql.MySQLError
			if !errors.As(err, &myErr) || myErr.Number != 1062 {
				t.Fatalf("MySQL 唯一冲突应是 *mysql.MySQLError{Number:1062}, got %T %v", err, err)
			}
		case "postgres":
			var pgErr interface{ SQLState() string }
			if !errors.As(err, &pgErr) || pgErr.SQLState() != "23505" {
				t.Fatalf("PG 唯一冲突应是 SQLSTATE 23505, got %T %v", err, err)
			}
		}
	})
}

// TestIntegrationDialectDateExprs 两方言真实执行日期表达式：DryRun 只能钉
// SQL 文本，这里验证 DATE_SUB / make_interval 的参数绑定与 DATE / to_char
// 的结果类型都能真跑。
func TestIntegrationDialectDateExprs(t *testing.T) {
	itEachBackend(t, func(t *testing.T, _ itBackend, db *gorm.DB) {
		itResetTable(t, db, &itDateRow{}, "gormx_it_dates")
		ctx := context.Background()

		// 用当天正午做锚点，避免测试恰逢午夜时自然日边界抖动。
		now := time.Now()
		day := time.Date(now.Year(), now.Month(), now.Day(), 12, 0, 0, 0, time.Local)
		for _, ts := range []time.Time{day, day.AddDate(0, 0, -10), day.AddDate(0, 0, -40)} {
			if err := db.WithContext(ctx).Create(&itDateRow{CreatedAt: ts}).Error; err != nil {
				t.Fatalf("seed created_at=%s: %v", ts, err)
			}
		}

		var recent int64
		if err := db.WithContext(ctx).Model(&itDateRow{}).
			Where("created_at >= (?)", NowMinusDays(db, 30)).
			Count(&recent).Error; err != nil {
			t.Fatalf("NowMinusDays count: %v", err)
		}
		if recent != 2 {
			t.Fatalf("NowMinusDays(30) 命中 %d 行, want 2", recent)
		}

		var byDay int64
		if err := db.WithContext(ctx).Model(&itDateRow{}).
			Where("created_at >= (?)", TodayMinusDays(db, 30)).
			Count(&byDay).Error; err != nil {
			t.Fatalf("TodayMinusDays count: %v", err)
		}
		if byDay != 2 {
			t.Fatalf("TodayMinusDays(30) 命中 %d 行, want 2", byDay)
		}

		var buckets []struct {
			Bucket string
			N      int64
		}
		expr := DateBucket(db, "created_at")
		if err := db.WithContext(ctx).Model(&itDateRow{}).
			Select(expr.SQL + " AS bucket, COUNT(*) AS n").
			Group("bucket").
			Order("bucket").
			Scan(&buckets).Error; err != nil {
			t.Fatalf("DateBucket group: %v", err)
		}
		if len(buckets) != 3 {
			t.Fatalf("DateBucket 得到 %d 个桶 (%v), want 3", len(buckets), buckets)
		}
		seen := make(map[string]struct{}, len(buckets))
		for _, b := range buckets {
			if b.N != 1 {
				t.Fatalf("bucket %q 行数 = %d, want 1", b.Bucket, b.N)
			}
			// 两方言必须是**严格同形**的 YYYY-MM-DD 文本：MySQL 走
			// DATE_FORMAT、PG 走 to_char，均与 DSN parseTime 选项无关。
			// 长度/解析同时钉住——RFC3339 等带时刻形态（len>10）直接失败。
			if len(b.Bucket) != len("2006-01-02") {
				t.Fatalf("bucket %q 不是 YYYY-MM-DD 文本（长度 %d）", b.Bucket, len(b.Bucket))
			}
			if _, err := time.Parse("2006-01-02", b.Bucket); err != nil {
				t.Fatalf("bucket %q 不是 YYYY-MM-DD 文本: %v", b.Bucket, err)
			}
			seen[b.Bucket] = struct{}{}
		}
		if len(seen) != 3 {
			t.Fatalf("三个种子日应得 3 个不同日期桶, got %d (%v)", len(seen), buckets)
		}
	})
}

type itSoftDeleteUniqueRow struct {
	ID      int64         `gorm:"primaryKey;autoIncrement"`
	Code    string        `gorm:"column:code;size:64;not null"`
	Deleted IntSoftDelete `gorm:"column:deleted;softDelete;default:0"`
}

func (itSoftDeleteUniqueRow) TableName() string { return "gormx_it_sd_unique" }

// TestIntegrationIntSoftDelete_UniqueAlive 真库钉子测试（#346）：
//   - PostgreSQL：执行 UniqueAliveIndexSQL 生成的部分唯一索引 DDL；
//   - MySQL：执行 IntSoftDelete 文档推荐的虚拟生成列 + 普通唯一索引 DDL；
//
// 两方言均验证「活跃行重复撞 IsUniqueViolation → 软删 → 同键重建成功 → 再重复撞 IsUniqueViolation」。
func TestIntegrationIntSoftDelete_UniqueAlive(t *testing.T) {
	itEachBackend(t, func(t *testing.T, backend itBackend, db *gorm.DB) {
		const table = "gormx_it_sd_unique"
		itResetTable(t, db, &itSoftDeleteUniqueRow{}, table)
		ctx := context.Background()

		switch backend.name {
		case "postgres":
			ddl, err := UniqueAliveIndexSQL("postgres", "ux_gormx_it_sd_unique_code", table, "deleted", "code")
			if err != nil {
				t.Fatalf("UniqueAliveIndexSQL: %v", err)
			}
			itMustExec(t, db, ddl)
		case "mysql":
			itMustExec(t, db, `ALTER TABLE gormx_it_sd_unique
				ADD COLUMN alive_flag TINYINT GENERATED ALWAYS AS (CASE WHEN deleted = 0 THEN 1 ELSE NULL END) VIRTUAL,
				ADD UNIQUE INDEX ux_gormx_it_sd_unique_code (code, alive_flag)`)
		}

		first := &itSoftDeleteUniqueRow{Code: "biz-key-1"}
		if err := db.WithContext(ctx).Create(first).Error; err != nil {
			t.Fatalf("first Create: %v", err)
		}
		if err := db.WithContext(ctx).Create(&itSoftDeleteUniqueRow{Code: "biz-key-1"}).Error; !IsUniqueViolation(err) {
			t.Fatalf("duplicate alive err = %v, want IsUniqueViolation=true", err)
		}
		if err := db.WithContext(ctx).Delete(first).Error; err != nil {
			t.Fatalf("soft Delete: %v", err)
		}
		if err := db.WithContext(ctx).Create(&itSoftDeleteUniqueRow{Code: "biz-key-1"}).Error; err != nil {
			t.Fatalf("recreate after soft delete must succeed, got %v", err)
		}
		if err := db.WithContext(ctx).Create(&itSoftDeleteUniqueRow{Code: "biz-key-1"}).Error; !IsUniqueViolation(err) {
			t.Fatalf("duplicate after recreate err = %v, want IsUniqueViolation=true", err)
		}
	})
}
