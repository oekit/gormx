package auditseal

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/oekit/pkg/auditchain"
)

// TestVerifyPaginationCoversDuplicateSeqRows 回归 gormx#488：chain_seq 重复时
// 旧 keyset 分页（chain_seq > last）会跨页跳过同序号行，尾行被篡改也能假绿。
func TestVerifyPaginationCoversDuplicateSeqRows(t *testing.T) {
	db := newDB(t)
	chain, err := auditchain.NewChain(tSpec.Fields)
	if err != nil {
		t.Fatalf("NewChain: %v", err)
	}
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mk := func(action string, seq int64, prev string) *tRow {
		r := &tRow{Action: action, Ts: ts, ChainSeq: seq, ChainPrev: prev}
		r.ChainHash = chain.HashRow(r)
		return r
	}
	r1 := mk("a", 1, auditchain.GenesisHash)
	r2 := mk("b", 2, r1.ChainHash)
	r3 := mk("c", 2, r2.ChainHash) // 重复 seq 的尾部行
	r3.Action = "tampered"         // 篡改内容但保留原 ChainHash
	if err = db.Create(&[]*tRow{r1, r2, r3}).Error; err != nil {
		t.Fatalf("create rows: %v", err)
	}
	res, err := Verify(context.Background(), db, tSpec, 2)
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if res.OK || res.Checked != 2 || !strings.Contains(res.Reason, "chain_seq") {
		t.Fatalf("重复 seq 尾行篡改必须判 red（链序号异常），实际 %+v", res)
	}
}

// TestVerifyPaginationNormalChain 证明 offset 分页在正常链、batch=1 时全量覆盖。
func TestVerifyPaginationNormalChain(t *testing.T) {
	db := newDB(t)
	rows := []*tRow{{Action: "a"}, {Action: "b"}, {Action: "c"}}
	if err := Seal(context.Background(), db, tSpec, rows); err != nil {
		t.Fatalf("Seal: %v", err)
	}
	res, err := Verify(context.Background(), db, tSpec, 1)
	if err != nil || !res.OK || res.Checked != 3 {
		t.Fatalf("正常链 batch=1 必须 3 行全通过，实际 res=%+v err=%v", res, err)
	}
}
