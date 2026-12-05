package gormx

// sequences_test.go —— 序列对齐（#226）。活体 PG 集成形态与 argus 相同：
// 无 DSN 环境变量即跳过（CI 不起 PG 容器）；方言门控/引号转义纯函数本地全测。

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// TestRepairSequences_UnsupportedDialect 非 PG 方言显式报错（advisory_lock
// 同口径：维护诉求在不支持方言上必须报错而不是静默跳过）。
func TestRepairSequences_UnsupportedDialect(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = RepairSequences(context.Background(), db)
	if !errors.Is(err, ErrSequenceRepairUnsupported) {
		t.Fatalf("sqlite 应返回 ErrSequenceRepairUnsupported, got %v", err)
	}

	_, err = RepairSequences(context.Background(), nil)
	if err == nil || err == ErrSequenceRepairUnsupported {
		t.Fatalf("nil db 应返回参数错误, got %v", err)
	}
}

// TestQuoteIdent 引号转义：内嵌双引号按 PG 规则翻倍；常规标识符原样钉住。
func TestQuoteIdent(t *testing.T) {
	cases := map[string]string{
		"finding_prints_id_seq": `"finding_prints_id_seq"`,
		`we"ird_seq`:            `"we""ird_seq"`,
		"a":                     `"a"`,
	}
	for in, want := range cases {
		if got := quoteIdent(in); got != want {
			t.Fatalf("quoteIdent(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestRepairSequences_LivePG 活体 PG（GORMX_TEST_PG_DSN）：复刻生产事故形态——
// 显式 ID 灌入（不经序列）→ 修复 → nextval 越过 max 且新插入成功 → 二次运行零修复。
func TestRepairSequences_LivePG(t *testing.T) {
	dsn := os.Getenv("GORMX_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GORMX_TEST_PG_DSN 未设置（PG 集成专用）")
	}
	openPG := func(t *testing.T) *gorm.DB {
		t.Helper()
		db, err := gorm.Open(postgres.Open(dsn), &gorm.Config{})
		if err != nil {
			t.Fatalf("open pg: %v", err)
		}
		return db
	}
	ctx := context.Background()
	db := openPG(t)

	// 事故复刻：显式 ID 灌入 + 序列停在 1。
	mustExec(t, db, `DROP TABLE IF EXISTS seq_repair_probe`)
	mustExec(t, db, `CREATE TABLE seq_repair_probe (id bigserial PRIMARY KEY, note text)`)
	mustExec(t, db, `INSERT INTO seq_repair_probe (id, note) VALUES (101, 'a'), (102, 'b')`)
	mustExec(t, db, `SELECT setval('seq_repair_probe_id_seq', 1, false)`)
	t.Cleanup(func() { mustExec(t, db, `DROP TABLE IF EXISTS seq_repair_probe`) })

	repaired, err := RepairSequences(ctx, db)
	if err != nil {
		t.Fatalf("RepairSequences: %v", err)
	}
	found := false
	for _, tb := range repaired {
		if tb == "seq_repair_probe" {
			found = true
		}
	}
	if !found {
		t.Fatalf("seq_repair_probe 应被修复（显式 ID 灌入后序列落后）: %v", repaired)
	}

	// 修复后走自增的插入必须成功且 id > 102。
	var id int64
	if ierr := db.WithContext(ctx).Raw(
		`INSERT INTO seq_repair_probe (note) VALUES ('c') RETURNING id`).Scan(&id).Error; ierr != nil {
		t.Fatalf("修复后插入失败（序列仍落后）: %v", ierr)
	}
	if id <= 102 {
		t.Fatalf("修复后新 id=%d 应 > 102", id)
	}

	// 幂等：二次运行零修复。
	again, err := RepairSequences(ctx, db)
	if err != nil {
		t.Fatalf("二次 RepairSequences: %v", err)
	}
	for _, tb := range again {
		if tb == "seq_repair_probe" {
			t.Fatalf("二次运行不应再修复 seq_repair_probe: %v", again)
		}
	}
}

func mustExec(t *testing.T, db *gorm.DB, sql string) {
	t.Helper()
	if err := db.Exec(sql).Error; err != nil {
		t.Fatalf("exec %q: %v", sql, err)
	}
}

// fakeSeqCatalog 是 seqCatalog 的可注入实现：并发 DDL 竞态无法在单测里真实
// 构造，用函数字段按需注入「序列已消失/权限错误」等形态，钉住分类与跳过逻辑。
type fakeSeqCatalog struct {
	listFn  func(ctx context.Context) ([]seqPair, error)
	stateFn func(ctx context.Context, seq string) (int64, bool, error)
	maxFn   func(ctx context.Context, table, col string) (int64, error)
	setFn   func(ctx context.Context, seq string, value int64) error
}

func (f *fakeSeqCatalog) list(ctx context.Context) ([]seqPair, error) {
	return f.listFn(ctx)
}

func (f *fakeSeqCatalog) state(ctx context.Context, seq string) (int64, bool, error) {
	return f.stateFn(ctx, seq)
}

func (f *fakeSeqCatalog) maxID(ctx context.Context, table, col string) (int64, error) {
	return f.maxFn(ctx, table, col)
}

func (f *fakeSeqCatalog) setVal(ctx context.Context, seq string, value int64) error {
	return f.setFn(ctx, seq, value)
}

// TestRepairSequences_SkipsVanishedSequences 并发 DDL 容错：枚举快照里的序列
// 在逐序列阶段报「已消失」（42P01 类型化 / sql.ErrNoRows / 码邻接文案）时
// 跳过该序列，其余照常修复；已消失的序列不得进 repaired 清单。
func TestRepairSequences_SkipsVanishedSequences(t *testing.T) {
	ctx := context.Background()
	vanished := &mockPGError{code: "42P01", msg: `ERROR: relation "gone_seq" does not exist (SQLSTATE 42P01)`}
	pairs := []seqPair{
		{Seq: "alive_seq", Table: "alive", Col: "id"},
		{Seq: "gone_state_seq", Table: "gone_state", Col: "id"},
		{Seq: "gone_max_seq", Table: "gone_max", Col: "id"},
		{Seq: "gone_set_seq", Table: "gone_set", Col: "id"},
	}
	var setCalls []string
	cat := &fakeSeqCatalog{
		listFn: func(context.Context) ([]seqPair, error) { return pairs, nil },
		stateFn: func(_ context.Context, seq string) (int64, bool, error) {
			switch seq {
			case "gone_state_seq":
				return 0, false, fmt.Errorf("wrap: %w", sql.ErrNoRows)
			default:
				return 1, false, nil
			}
		},
		maxFn: func(_ context.Context, table, _ string) (int64, error) {
			switch table {
			case "gone_max":
				return 0, fmt.Errorf("wrap: %w", vanished)
			default:
				return 100, nil
			}
		},
		setFn: func(_ context.Context, seq string, _ int64) error {
			if seq == "gone_set_seq" {
				// 文本码邻接兜底形态：驱动层未透出类型化 SQLState。
				return errors.New(`ERROR: relation "gone_set_seq" does not exist (SQLSTATE 42P01)`)
			}
			setCalls = append(setCalls, seq)
			return nil
		},
	}

	repaired, err := repairSequences(ctx, cat)
	if err != nil {
		t.Fatalf("已消失序列应跳过而不是整批失败: %v", err)
	}
	if len(repaired) != 1 || repaired[0] != "alive" {
		t.Fatalf("repaired = %v, want [alive]（已消失的不得计入）", repaired)
	}
	if len(setCalls) != 1 || setCalls[0] != "alive_seq" {
		t.Fatalf("setVal 调用 = %v, want 仅 [alive_seq]", setCalls)
	}
}

// TestRepairSequences_NonVanishedErrorAborts 非「已消失」错误仍整批失败并
// 返回已修复前缀——跳过只针对 42P01/零行，不能把权限等真实故障静默吞掉。
func TestRepairSequences_NonVanishedErrorAborts(t *testing.T) {
	ctx := context.Background()
	denied := &mockPGError{code: "42501", msg: "ERROR: permission denied for sequence broken_seq"}
	cat := &fakeSeqCatalog{
		listFn: func(context.Context) ([]seqPair, error) {
			return []seqPair{
				{Seq: "ok_seq", Table: "ok", Col: "id"},
				{Seq: "broken_seq", Table: "broken", Col: "id"},
			}, nil
		},
		stateFn: func(_ context.Context, seq string) (int64, bool, error) {
			if seq == "broken_seq" {
				return 0, false, fmt.Errorf("read: %w", denied)
			}
			return 1, false, nil
		},
		maxFn: func(context.Context, string, string) (int64, error) { return 10, nil },
		setFn: func(context.Context, string, int64) error { return nil },
	}

	repaired, err := repairSequences(ctx, cat)
	if err == nil {
		t.Fatal("权限错误必须返回 error，不能被当成已消失跳过")
	}
	var pgErr *mockPGError
	if !errors.As(err, &pgErr) || pgErr.SQLState() != "42501" {
		t.Fatalf("错误链应保留原始 SQLSTATE 42501, got %v", err)
	}
	if len(repaired) != 1 || repaired[0] != "ok" {
		t.Fatalf("repaired = %v, want [ok]（已修复前缀）", repaired)
	}
}

// TestIsVanishedSequence 错误分类判据：类型化 42P01 与零行可跳过；其它
// SQLSTATE、裸 "42P01" 数字、无码文案都不算「已消失」（窄判据）。
func TestIsVanishedSequence(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"sql.ErrNoRows", sql.ErrNoRows, true},
		{"wrapped sql.ErrNoRows", fmt.Errorf("scan: %w", sql.ErrNoRows), true},
		{"typed 42P01", &mockPGError{code: "42P01", msg: "relation does not exist"}, true},
		{"wrapped typed 42P01", fmt.Errorf("read: %w", &mockPGError{code: "42P01", msg: "x"}), true},
		{"typed 42501", &mockPGError{code: "42501", msg: "permission denied"}, false},
		{"text code-adjacent", errors.New(`ERROR: relation "a" does not exist (SQLSTATE 42P01)`), true},
		{"bare 42P01 digits", errors.New("syntax error at column 42P01"), false},
		{"text without code", errors.New(`relation "a" does not exist`), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := isVanishedSequence(c.err); got != c.want {
				t.Fatalf("isVanishedSequence(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}
