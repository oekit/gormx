package auditseal

import (
	"context"
	"database/sql"
	"os"
	"testing"
	"time"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// mysqlITRow 是真实 MySQL 集成测试的审计行模型（独立表名，避免与其他测试冲突）。
type mysqlITRow struct {
	ID        uint `gorm:"primaryKey"`
	Action    string
	Ts        time.Time
	ChainSeq  int64
	ChainPrev string
	ChainHash string
}

func (r *mysqlITRow) TableName() string { return "auditseal_it" }

var mysqlITSpec = Spec[mysqlITRow]{
	Table: "auditseal_it",
	Fields: func(r *mysqlITRow) []string {
		return []string{TsKey(r.Ts), r.Action, r.ChainPrev}
	},
	Seq:      func(r *mysqlITRow) int64 { return r.ChainSeq },
	PrevHash: func(r *mysqlITRow) string { return r.ChainPrev },
	Hash:     func(r *mysqlITRow) string { return r.ChainHash },
	Set: func(r *mysqlITRow, seq int64, prev, hash string) {
		r.ChainSeq, r.ChainPrev, r.ChainHash = seq, prev, hash
	},
}

// TestSealMySQLLockCoversCommitAndReleases 覆盖 MySQL 分支（GET_LOCK/RELEASE_LOCK）：
// 锁作用域必须覆盖完整事务（Commit 之后才释放），且连续两次 Seal 的链_seq 必须
// 连续续接；锁在 Seal 返回后必须已释放（gormx#484）。
func TestSealMySQLLockCoversCommitAndReleases(t *testing.T) {
	dsn := os.Getenv("GORMX_TEST_MYSQL_DSN")
	if dsn == "" {
		t.Skip("GORMX_TEST_MYSQL_DSN 未设置；跳过真实 MySQL 集成测试")
	}
	db, err := gorm.Open(mysql.Open(dsn), &gorm.Config{})
	if err != nil {
		t.Fatalf("open mysql: %v", err)
	}
	if err = db.Exec("DROP TABLE IF EXISTS auditseal_it").Error; err != nil {
		t.Fatalf("drop table: %v", err)
	}
	if err = db.AutoMigrate(&mysqlITRow{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	t.Cleanup(func() {
		_ = db.Exec("DROP TABLE IF EXISTS auditseal_it").Error
	})

	ctx := context.Background()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err = Seal(ctx, db, mysqlITSpec, []*mysqlITRow{{Action: "a", Ts: ts}, {Action: "b", Ts: ts}}); err != nil {
		t.Fatalf("Seal #1: %v", err)
	}
	var used sql.NullInt64
	if err = db.Raw("SELECT IS_USED_LOCK(?)", "auditseal_it_chain").Scan(&used).Error; err != nil {
		t.Fatalf("IS_USED_LOCK: %v", err)
	}
	if used.Valid {
		t.Fatalf("Seal 返回后链锁仍被持有（connection id=%d）——收尾未释放", used.Int64)
	}

	if err = Seal(ctx, db, mysqlITSpec, []*mysqlITRow{{Action: "c", Ts: ts}}); err != nil {
		t.Fatalf("Seal #2: %v", err)
	}
	res, err := Verify(ctx, db, mysqlITSpec, 0)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !res.OK || res.Checked != 3 {
		t.Fatalf("期望 3 行全通过，实际 %+v", res)
	}
	var seqs []int64
	if err = db.Table("auditseal_it").Order("chain_seq").Pluck("chain_seq", &seqs).Error; err != nil {
		t.Fatalf("pluck chain_seq: %v", err)
	}
	if len(seqs) != 3 || seqs[0] != 1 || seqs[1] != 2 || seqs[2] != 3 {
		t.Fatalf("chain_seq 必须连续 1,2,3，实际 %v", seqs)
	}
}
