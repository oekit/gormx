package auditseal

import (
	"context"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

// 测试行：模拟各服务的审计模型（只保留链相关 + 一个业务字段）。
type tRow struct {
	ID        uint `gorm:"primaryKey"`
	Action    string
	Ts        time.Time
	ChainSeq  int64
	ChainPrev string
	ChainHash string
}

func (r *tRow) TableName() string { return "t_audit" }

var tSpec = Spec[tRow]{
	Table: "t_audit",
	Fields: func(r *tRow) []string {
		return []string{TsKey(r.Ts), r.Action, r.ChainPrev}
	},
	Seq:      func(r *tRow) int64 { return r.ChainSeq },
	PrevHash: func(r *tRow) string { return r.ChainPrev },
	Hash:     func(r *tRow) string { return r.ChainHash },
	Set: func(r *tRow, seq int64, prev, hash string) {
		r.ChainSeq, r.ChainPrev, r.ChainHash = seq, prev, hash
	},
}

func newDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file::memory:?cache=shared"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if err := db.AutoMigrate(&tRow{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	db.Exec("DELETE FROM t_audit")
	return db
}

func TestSealAndVerifyOK(t *testing.T) {
	db := newDB(t)
	rows := []*tRow{{Action: "a"}, {Action: "b"}, {Action: "c"}}
	if err := Seal(context.Background(), db, tSpec, rows); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	res, err := Verify(context.Background(), db, tSpec, 0)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !res.OK || res.Checked != 3 {
		t.Fatalf("期望 3 行全通过，实际 %+v", res)
	}
}

func TestVerifyDetectsTamper(t *testing.T) {
	db := newDB(t)
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "a"}, {Action: "b"}}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// 篡改中间行的业务字段（模拟攻击者改审计内容但保留链值）
	db.Exec("UPDATE t_audit SET action = 'hacked' WHERE chain_seq = 2")
	res, _ := Verify(context.Background(), db, tSpec, 0)
	if res.OK {
		t.Fatal("篡改必须被检出")
	}
}

func TestVerifyDetectsDeletedRow(t *testing.T) {
	db := newDB(t)
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "a"}, {Action: "b"}, {Action: "c"}}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	db.Exec("DELETE FROM t_audit WHERE chain_seq = 2")
	res, _ := Verify(context.Background(), db, tSpec, 0)
	if res.OK {
		t.Fatal("删行必须被检出（链不连续）")
	}
}

// 存量未密封行（启用前数据，chain_seq=0）不能让链假断——以首行 prev 为锚。
func TestVerifyToleratesLegacyUnsealedRows(t *testing.T) {
	db := newDB(t)
	db.Exec("INSERT INTO t_audit (action, chain_seq, chain_prev, chain_hash) VALUES ('legacy', 0, '', '')")
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "a"}, {Action: "b"}}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	res, err := Verify(context.Background(), db, tSpec, 0)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !res.OK {
		t.Fatalf("存量未密封行不应造成假断: %+v", res)
	}
}

func TestSealContinuesChainAcrossCalls(t *testing.T) {
	db := newDB(t)
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "a"}}); err != nil {
		t.Fatalf("Seal1: %v", err)
	}
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "b"}}); err != nil {
		t.Fatalf("Seal2: %v", err)
	}
	var rows []*tRow
	db.Order("chain_seq").Find(&rows)
	if len(rows) != 2 || rows[1].ChainSeq != 2 {
		t.Fatalf("链序应连续: %+v", rows)
	}
	if rows[1].ChainPrev != rows[0].ChainHash {
		t.Fatal("第二段应衔接第一段链尾")
	}
}

// 存储精度回归（2026-12-09 复核缺陷）：canonical 若用微秒，MySQL datetime(3)
// 读回截断到毫秒 ⇒ 重算哈希对不上 ⇒ 校验假断。TsKey 必须让「亚毫秒」与
// 「毫秒截断后」产生同一串。
func TestTsKeyMillisecondStable(t *testing.T) {
	base := time.Date(2026, 12, 9, 7, 30, 12, 0, time.UTC)
	withNanos := base.Add(123456789 * time.Nanosecond) // .123456789
	truncated := withNanos.Truncate(time.Millisecond)  // .123（DB 读回形态）
	if TsKey(withNanos) != TsKey(truncated) {
		t.Fatalf("亚毫秒与毫秒截断必须同串：%q vs %q", TsKey(withNanos), TsKey(truncated))
	}
	// 时区不影响（统一 UTC）
	local := withNanos.In(time.FixedZone("CST", 8*3600))
	if TsKey(local) != TsKey(withNanos) {
		t.Fatal("时区不应改变 canonical 时间串")
	}
}

// 存储精度端到端回归：密封时 Ts 含纳秒，MySQL datetime(3) 读回只剩毫秒。
// 校验必须仍然通过——否则链在**每次**部署后都会假断（2026-12-09 复核缺陷）。
func TestVerifySurvivesMillisecondStorageTruncation(t *testing.T) {
	db := newDB(t)
	ns := time.Date(2026, 12, 9, 7, 30, 12, 123456789, time.UTC)
	if err := Seal(context.Background(), db, tSpec, []*tRow{{Action: "a", Ts: ns}}); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// 方言把时间截断到毫秒（MySQL datetime(3) 的真实读回形态）
	truncated := ns.Truncate(time.Millisecond)
	if err := db.Exec("UPDATE t_audit SET ts = ?", truncated).Error; err != nil {
		t.Fatalf("update: %v", err)
	}
	res, err := Verify(context.Background(), db, tSpec, 0)
	if err != nil || !res.OK {
		t.Fatalf("毫秒截断后校验应通过: res=%+v err=%v", res, err)
	}
}
