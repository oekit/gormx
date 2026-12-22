// sequences.go —— PG 自增序列对齐（#226）。
//
// 背景：显式 ID 灌库形态（逐表 COPY/dbcopy/逻辑迁移）插入行但不推进序列，
// 序列停在低位后所有走自增的新插入永久撞主键冲突（PG 23505）。失败形态
// 是逐条冲突而非启动失败，且只打挂低流量表（高流量表靠撞墙烧 seq 迟早
// 越过 max「自愈」，更隐蔽）——argus 生产曾因此静默丢数两周（finding_prints
// 序列 990 vs max(id)=1157，2026-11-05 dbcopy 后至 11-21 修复）。
//
// 语义：对每个 serial/identity 序列，next value <= max(列) 即 setval(max+1)。
// 幂等、无副作用（序列前进是安全的；不动数据行）；健康序列零动作。
// SQLite 无此问题（rowid 按 max+1 自取）；MySQL AUTO_INCREMENT 在插入
// 撞已有 id 时同样会失败，但历史迁移未用显式 ID 灌库形态——如遇同类问题
// 按本文件同思路补方言分支。
//
// 不支持方言显式报错（同 advisory_lock 先例：维护诉求在不支持方言上
// 必须报错而不是静默跳过——静默会让调用方误以为已对齐）。
package gormx

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"gorm.io/gorm"
)

// ErrSequenceRepairUnsupported 非 PG 方言请求序列对齐时返回。
// 调用方若想全方言统一调用，须自行按方言门控（与 advisory_lock 同口径）。
var ErrSequenceRepairUnsupported = errors.New("gormx: 序列对齐仅支持 postgres 方言")

// RepairSequences 对给定 GORM 连接（须为 PG）做序列对齐，返回被修复的
// 表清单（空 = 全部健康）。幂等：可每次启动调用，健康序列零动作。
//
// 实现：pg_depend 枚举全部 serial/identity 序列及其归属列（serial 的依赖
// 类型为 'a'，identity 列序列为 'i'，两者都要纳入）；每序列读
// last_value/is_called 得 next；next <= 该列 max(id) 即 setval(max+1, false)
// （is_called=false 语义：下一个 nextval 恰好发 max+1）。空表 max=0 跳过。
// 序列/表的 schema 名随枚举结果一并取出，state/maxID/setval 全部按
// schema 限定引用，不依赖 search_path（防同表名跨 schema 改错对象）。
//
// 并发 DDL 下尽力而为：枚举是快照，逐序列读取/回写之间其他会话可能 DROP
// 表/序列（42P01 relation does not exist，或查询得零行）。这类「已消失」
// 序列直接跳过——它无需修复，也不该让同批其余序列整批失败；手上有真实
// 故障（权限/连接/语法等）时仍返回 error（已修复的序列已落地并随列表返回）。
func RepairSequences(ctx context.Context, db *gorm.DB) ([]string, error) {
	if db == nil {
		return nil, errors.New("gormx: RepairSequences 需要非 nil *gorm.DB")
	}
	dialector := db.Dialector
	if dialector == nil {
		return nil, errors.New("gormx: RepairSequences 需要已装配方言的 *gorm.DB")
	}
	if name := dialector.Name(); name != "postgres" {
		return nil, fmt.Errorf("%w（当前 %q）", ErrSequenceRepairUnsupported, name)
	}
	return repairSequences(ctx, pgSeqCatalog{db: db})
}

// seqPair 是 pg_depend 枚举出的一行：序列（含所属 schema）+ 归属表（含所属
// schema）/列。seq schema 与 table schema 分开保存：ALTER SEQUENCE SET SCHEMA
// 后序列可位于与表不同的 schema。
type seqPair struct {
	SeqSchema   string
	Seq         string
	TableSchema string
	Table       string
	Col         string
}

// seqCatalog 是 RepairSequences 的查询面（单测可注入 fake）：并发 DDL 竞态
// 无法在单测里真实构造，错误分类与「已消失跳过」逻辑用 fake 钉住；生产实现
// 是 pgSeqCatalog。
type seqCatalog interface {
	// list 枚举全部 serial/identity 序列及其归属表/列。
	list(ctx context.Context) ([]seqPair, error)
	// state 返回序列当前状态：isCalled=false 时 lastValue 即下一待发值。
	state(ctx context.Context, schema, seq string) (lastValue int64, isCalled bool, err error)
	// maxID 返回归属列当前最大值（空表 0）。
	maxID(ctx context.Context, schema, table, col string) (int64, error)
	// setVal 把序列设为 value 且 is_called=false（下一 nextval 恰好发 value）。
	setVal(ctx context.Context, schema, seq string, value int64) error
}

// pgSeqCatalog 是 seqCatalog 的 PG 生产实现。
type pgSeqCatalog struct{ db *gorm.DB }

// pgListSequencesSQL 枚举 serial（deptype='a'）与 identity（deptype='i'）
// 序列及其归属表/列，并带出序列与表各自的 schema 名。classid/refclassid
// 限定 pg_class，避免把序列对 namespace 等其它 catalog 的依赖误连进来。
const pgListSequencesSQL = `
	SELECT ns.nspname AS seq_schema, s.relname AS seq,
	       nt.nspname AS table_schema, t.relname AS "table", a.attname AS col
	FROM pg_class s
	JOIN pg_depend d ON d.objid = s.oid
		AND d.deptype IN ('a','i')
		AND d.classid = 'pg_class'::regclass
		AND d.refclassid = 'pg_class'::regclass
	JOIN pg_class t ON t.oid = d.refobjid
	JOIN pg_attribute a ON a.attrelid = t.oid AND a.attnum = d.refobjsubid
	JOIN pg_namespace ns ON ns.oid = s.relnamespace
	JOIN pg_namespace nt ON nt.oid = t.relnamespace
	WHERE s.relkind = 'S'`

func (c pgSeqCatalog) list(ctx context.Context) ([]seqPair, error) {
	var pairs []seqPair
	if err := c.db.WithContext(ctx).Raw(pgListSequencesSQL).Scan(&pairs).Error; err != nil {
		return nil, err
	}
	return pairs, nil
}

func (c pgSeqCatalog) state(ctx context.Context, schema, seq string) (int64, bool, error) {
	var lastValue int64
	var isCalled bool
	if err := c.db.WithContext(ctx).Raw(
		fmt.Sprintf(`SELECT last_value, is_called FROM %s`, quoteQualifiedIdent(schema, seq))).
		Row().Scan(&lastValue, &isCalled); err != nil {
		return 0, false, err
	}
	return lastValue, isCalled, nil
}

func (c pgSeqCatalog) maxID(ctx context.Context, schema, table, col string) (int64, error) {
	var maxID int64
	if err := c.db.WithContext(ctx).Raw(
		fmt.Sprintf(`SELECT COALESCE(MAX(%s), 0) FROM %s`,
			quoteIdent(col), quoteQualifiedIdent(schema, table))).
		Row().Scan(&maxID); err != nil {
		return 0, err
	}
	return maxID, nil
}

func (c pgSeqCatalog) setVal(ctx context.Context, schema, seq string, value int64) error {
	// setval 首参是序列名文本（regclass 输入形态）；带 schema 的限定名经
	// quoteQualifiedIdent 逐段双引号钉住后作为参数绑定交给驱动转义，避免依赖
	// search_path 改错同名的其它 schema 序列。setval(max+1, false) 语义：
	// 下一个 nextval 恰好发 max+1。
	return c.db.WithContext(ctx).Exec(
		`SELECT setval(?, ?, false)`, quoteQualifiedIdent(schema, seq), value).Error
}

// repairSequences 是 RepairSequences 的注入内核：逐序列读状态/最大值并按需
// setval；遇「已消失」错误跳过该序列继续其余。
func repairSequences(ctx context.Context, cat seqCatalog) ([]string, error) {
	pairs, err := cat.list(ctx)
	if err != nil {
		return nil, fmt.Errorf("gormx: 枚举序列失败: %w", err)
	}

	var repaired []string
	for _, p := range pairs {
		lastValue, isCalled, err := cat.state(ctx, p.SeqSchema, p.Seq)
		if err != nil {
			if isVanishedSequence(err) {
				continue
			}
			return repaired, fmt.Errorf("gormx: 读序列 %s 失败: %w", p.Seq, err)
		}
		next := lastValue
		if isCalled {
			next = lastValue + 1
		}
		// 表当前最大 id（空表 0 → 无需修复）。
		maxID, err := cat.maxID(ctx, p.TableSchema, p.Table, p.Col)
		if err != nil {
			if isVanishedSequence(err) {
				continue
			}
			return repaired, fmt.Errorf("gormx: 读 %s.%s 最大值失败: %w", p.Table, p.Col, err)
		}
		if maxID == 0 || next > maxID {
			continue
		}
		if err := cat.setVal(ctx, p.SeqSchema, p.Seq, maxID+1); err != nil {
			if isVanishedSequence(err) {
				continue
			}
			return repaired, fmt.Errorf("gormx: setval %s 失败: %w", p.Seq, err)
		}
		repaired = append(repaired, p.Table)
	}
	return repaired, nil
}

// pgUndefinedTableSQLState 是 PostgreSQL undefined_table 的 SQLSTATE：表/
// 序列/视图在语句执行时已不存在（DROP 后）统一报此码。
const pgUndefinedTableSQLState = "42P01"

// isVanishedSequence 判断 err 是否表示「序列或其归属表在枚举后已消失」：
// 唯一可跳过（无需修复）的错误类别。判据分层、窄化：
//
//   - 类型化：errors.As 命中 SQLState() 投影（pgx *pgconn.PgError，GORM
//     包装层透明）且 SQLSTATE == 42P01——协议层契约，不受文案/语言影响；
//   - 零行：sql.ErrNoRows（语句执行时对象已在读取间隙消失的另一种形态）；
//   - 兜底：错误文本的码邻接形态 "(SQLSTATE 42P01)"（与 IsUniqueViolation
//     同口径；裸 "42P01" 不匹配，避免把列号/端口等文本误判成对象消失）。
//
// 其余错误（权限/连接/语法等）不在此列，仍整批失败——宽文案匹配会把真实
// 故障掩盖成「已消失跳过」。注释说明：本仓 PG 驱动固定 pgx，类型化分支是
// 主判据；文本兜底只服务驱动层未透出类型化错误的边缘形态。
func isVanishedSequence(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sql.ErrNoRows) {
		return true
	}
	var pg pgSQLStater
	if errors.As(err, &pg) && pg.SQLState() == pgUndefinedTableSQLState {
		return true
	}
	return strings.Contains(err.Error(), "(SQLSTATE "+pgUndefinedTableSQLState+")")
}

// quoteQualifiedIdent 生成 schema 限定标识符（`"schema"."name"`）；schema
// 为空时退回单段引用（测试/无 schema 场景）。setval 的 regclass 文本参数同样
// 接受该双引号限定形态。
func quoteQualifiedIdent(schema, name string) string {
	if schema == "" {
		return quoteIdent(name)
	}
	return quoteIdent(schema) + "." + quoteIdent(name)
}

// quoteIdent 双引号钉标识符（来自 pg_catalog，天然可信；仍按 PG 规则转义
// 内嵌引号防拼 SQL 面意外）。
func quoteIdent(id string) string {
	quoted := `"`
	for _, r := range id {
		if r == '"' {
			quoted += `""`
			continue
		}
		quoted += string(r)
	}
	return quoted + `"`
}
