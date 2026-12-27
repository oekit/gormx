// Package migrate 提供「裸 SQL 脚本 + 清单」的建表/升级执行器。
//
// 形态约定（与既有消费方互通，不可改）：
//   - 脚本清单**单层平铺**：install 与 upgrade 共用一份列表，按 Target 前缀选目录
//   - 幂等兜底按语句类型分派：DDL 重复对象错误（建表/索引/列已存在、DROP
//     不存在的对象等）跳过；数据语句的唯一键冲突仅显式幂等 INSERT（INSERT
//     IGNORE / INSERT OR IGNORE / ON CONFLICT / ON DUPLICATE KEY UPDATE）放行，
//     普通 INSERT/UPDATE/DELETE 的唯一冲突一律视为致命（不再静默跳过）；
//     多列 ALTER TABLE ... ADD a, ADD b 失败时自动拆成单列逐条执行（MySQL
//     的多列 ADD 是原子的，直接跳过会漏掉真正需要新增的列；非 ADD 子句不连坐
//     ADD 条目，head 也入守卫，#164）
//
// # 已知局限：不支持 DELIMITER / 存储过程脚本（#104）
//
// SplitStatements 按「引号外分号切分」工作，没有 DELIMITER 状态机——MySQL
// 存储过程/触发器脚本（DELIMITER $$ ... END$$ DELIMITER ;）的过程体内分号
// 会被当作语句终止符逐条拆出，必然语法报错导致迁移中止。此类脚本请经专用
// 迁移通道；执行中命中 DELIMITER 指令时打 WARN 指明根因（否则消费方看到的
// 是过程体第一句的语法错误，不会指向切分器局限）。
// 生命周期: Experimental
package migrate

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"path"
	"reflect"
	"strings"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/internal/sqltext"
	"github.com/oekit/logx"
	"github.com/oekit/pkg/contextx"
	bizerrors "github.com/oekit/pkg/errors"
	"gorm.io/gorm"
)

// Options 是一次迁移执行的配置。
type Options struct {
	// Target 目标标识（如 "mysql" / "postgre"），用于拼脚本目录 <Root>/<Target>/<script>。
	Target string
	// Install 安装脚本清单（按序全量执行）。
	Install []string
	// Upgrade 升级脚本清单（install 之后按序全量执行）。
	Upgrade []string
	// FS 脚本来源（embed.FS / os.DirFS / fstest.MapFS 均可）。
	FS fs.FS
	// Root 脚本根目录（FS 内的相对路径，如 "ddl"）。
	Root string
	// LockKey 非空时，RunContext 把全量执行包进 gormx.RunWithAdvisoryLock 的
	// 会话级咨询锁内（#98：多副本同时首启的 DDL 串行化组合口）。
	//
	//   - 空 = 不加锁（缺省行为不变；单副本/开发环境）；
	//   - 键为字符串，跨副本用**同一字符串**即互斥；建议口径取稳定业务
	//     维度（如 db 名 + 表清单哈希）——每库一个键会在多服务共用库时
	//     互锁，每 target/表一个键粒度又太细（本就该一起串行化的脚本
	//     被拆成并行）；
	//   - 内部经 FNV-1a 64 折成 int64 会话键（PG/MySQL 咨询锁键域），
	//     同一字符串必得同一 int64；不同字符串碰撞概率 2^-64 量级；
	//   - 拿锁阻塞直到获得或 ctx 取消（#177：ctx 可中断无限阻塞的拿锁），
	//     拿锁失败/执行失败都返回错误 = fail-closed：交给部署的重启策略重试，
	//     比静默无锁执行安全（多副本并发 DDL 正是要防的事故形态）；
	//   - 方言不支持会话级咨询锁（sqlite 等）显式返回
	//     gormx.ErrAdvisoryLockUnsupported——与 RunWithAdvisoryLock 的
	//     方言策略对齐，不静默降级为无锁执行。
	LockKey string
}

// RunContext 依次执行 install 与 upgrade 全量脚本，并让 ctx 贯穿全链路（#177）。
//
// 全量执行（而非记账只跑增量）是刻意的：脚本本身被设计成幂等
// （CREATE TABLE IF NOT EXISTS / INSERT IGNORE 等），重复执行靠幂等 + 异常兜底保证安全。
//
// Options.LockKey 非空时，全量执行在会话级咨询锁内串行化（多副本首启
// DDL 互斥，见 Options.LockKey 文档）。
//
// ctx 的作用：
//
//   - 每条语句经 d.WithContext(ctx).Exec 执行——ctx 取消/超时即中断，
//     DDL 不再「一旦卡住只能杀进程」；
//   - LockKey 路径把 ctx 传入 RunWithAdvisoryLock——MySQL GET_LOCK(?, -1)
//     的无限阻塞拿锁可被 ctx 取消中断（未拿到锁的路径无锁可解）。
//
// ctx 为 nil 时按 context.Background() 处理。
func RunContext(ctx context.Context, d *gorm.DB, opts Options) error {
	ctx = contextx.OrBackground(ctx)
	exec := func(tx *gorm.DB) error { return runScripts(ctx, tx, opts) }
	if opts.LockKey == "" {
		return exec(d)
	}
	return gormx.RunWithAdvisoryLock(ctx, d, lockKeyInt(opts.LockKey), exec)
}

// runScripts 依次执行 install 与 upgrade 清单。
func runScripts(ctx context.Context, d *gorm.DB, opts Options) error {
	for _, script := range opts.Install {
		if err := execScript(ctx, d, opts, script); err != nil {
			return err
		}
	}
	for _, script := range opts.Upgrade {
		if err := execScript(ctx, d, opts, script); err != nil {
			return err
		}
	}
	return nil
}

// lockKeyInt 把字符串锁键折叠为 int64 会话咨询锁键（FNV-1a 64）。
// 键域口径与 gormx.RunWithAdvisoryLock 一致（PG 咨询锁原生 int64 单键、
// MySQL GET_LOCK 十进制串语义），折叠是确定性的：同一字符串跨副本必然
// 得到同一 int64，互斥才成立。
func lockKeyInt(key string) int64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	return int64(h.Sum64())
}

// execScript 执行一个 SQL 文件。
func execScript(ctx context.Context, d *gorm.DB, opts Options, script string) error {
	// path.Join 而非字符串拼接：embed.FS 走 fs.ValidPath，"./mysql/x" 这种
	// 带前导成分的路径直接判不存在（Root="" 或 "." 的消费方会全量误报缺文件）。
	path := path.Join(opts.Root, opts.Target, script)
	content, err := fs.ReadFile(opts.FS, path)
	if err != nil {
		return bizerrors.Wrapf(err, "读取 SQL 文件 %s", path)
	}
	logx.Delegating("gormx.migrate").Info("执行数据库脚本", "script", path)

	stmts, err := SplitStatements(string(content), WithDialect(opts.Target))
	if err != nil {
		return bizerrors.Wrapf(err, "SQL 切分失败 %s", path)
	}
	warnedDelimiter := false
	for i, stmt := range stmts {
		// DELIMITER 指令出现 = 脚本面超出切分器能力（#104）：fail-loud 之前
		// 先把根因说清楚——后续碎片执行报的是过程体语法错误，不指向这里。
		if !warnedDelimiter && isDelimiterDirective(stmt) {
			logx.Delegating("gormx.migrate").Warn(
				"脚本含 DELIMITER 指令：SplitStatements 不支持 DELIMITER/存储过程脚本（过程体内的分号会被当作语句终止符逐条拆出、必然语法报错）——此类脚本请经专用迁移通道处理",
				"script", path)
			warnedDelimiter = true
		}
		if err := execStatement(ctx, d, path, i+1, stmt); err != nil {
			return err
		}
	}
	return nil
}

// isDelimiterDirective 报告语句是否以 DELIMITER 指令开头（MySQL 客户端指令，
// 大小写不敏感）。它不是 SQL 语句——出现即说明脚本依赖 DELIMITER 语义。
func isDelimiterDirective(stmt string) bool {
	fields := strings.Fields(strings.TrimSpace(stmt))
	return len(fields) > 0 && strings.EqualFold(fields[0], "DELIMITER")
}

// execStatement 执行单条 SQL，必要时做幂等降级。
// 语句经 d.WithContext(ctx).Exec 执行（#177）：ctx 取消/超时即中断。
func execStatement(ctx context.Context, d *gorm.DB, path string, idx int, stmt string) error {
	trimmed := strings.TrimSpace(stmt)
	if trimmed == "" {
		return nil
	}
	err := d.WithContext(ctx).Exec(trimmed).Error
	if err == nil {
		return nil
	}
	if !isIgnorableStatementError(trimmed, err) {
		return fmt.Errorf("执行 SQL 文件 %s 第 %d 条语句失败: %w\nSQL: %s", path, idx, err, trimmed)
	}
	// 整条跳过前，先尝试把「多列 ADD」拆成单列逐条执行 ——
	// MySQL 的 ALTER TABLE ... ADD a, ADD b 是原子操作，只要有一列已存在就整条失败，
	// 直接跳过会导致「已存在的列」后面那些**真正需要新增的列也被漏掉**。
	if ok, splitErr := execSplitAlters(ctx, d, trimmed); ok {
		if splitErr != nil {
			return fmt.Errorf("执行 SQL 文件 %s 第 %d 条语句（拆分后）失败: %w\nSQL: %s", path, idx, splitErr, trimmed)
		}
		logx.Delegating("gormx.migrate").Debug("多列 ALTER 已拆分执行", "script", path, "index", idx)
		return nil
	}
	logx.Delegating("gormx.migrate").Debug("跳过幂等语句", "script", path, "index", idx)
	return nil
}

// execSplitAlters 把 `ALTER TABLE t ADD a ..., ADD b ...` 拆成多条单列 ALTER 逐条执行。
//
// MySQL 的多列 ALTER 是原子操作，只要有一个子句失败（如某列已存在）就整条
// 失败——直接跳过会漏掉真正需要新增的列。拆分以「每条子句一个 ALTER」逐条
// 执行（牺牲子句间原子性，换取幂等重跑的可增量性）。
//
// 非 ADD 子句守卫（head 也入守卫，#164）：非 ADD 子句（如 DROP/CHANGE/MODIFY）
// 绝不与 ADD 条目合并进同一条拆分语句——合并携带时它的 ignorable 失败会把
// 要加的列整条连坐吞掉（迁移绿、schema 永久缺列）：
//
//   - tail（首个 ADD 之后的条目）混入非 ADD 子句：不做拆分（原契约口径，
//     走整条语句的幂等跳过路径）；
//   - head（首个 ADD 之前，#164 此前只查 parts 漏检 head）混入非 ADD 子句：
//     head 子句逐条**单独先执行**（失败 ignorable 跳过、否则上抛），ADD
//     条目只带 `ALTER TABLE <表>` 前缀裸拆——按 issue 修法二「head 的可
//     ignorable 子句单独先执行/剥离，不动它就不该连坐 ADD 条目」。
//
// 返回 (是否发生了拆分, 首个非幂等错误)。
func execSplitAlters(ctx context.Context, d *gorm.DB, stmt string) (bool, error) {
	prefix, clauses, ok := splitAlterTable(stmt)
	if !ok {
		return false, nil
	}
	// 以首个 ADD 切开 head/tail：之前的都是 head 子句，之后的必须全是 ADD
	firstAdd := -1
	for i, c := range clauses {
		if isAddClause(c) {
			firstAdd = i
			break
		}
	}
	if firstAdd < 0 || len(clauses) < 2 {
		return false, nil
	}
	headClauses := clauses[:firstAdd]
	addClauses := clauses[firstAdd:]

	// tail 守卫：ADD 条目之间混入非 ADD 子句（如 DROP/CHANGE/MODIFY）时不做拆分
	for _, c := range addClauses {
		if !isAddClause(c) {
			return false, nil
		}
	}

	// head 守卫（#164）：head 子句逐条单独先执行，绝不携带进 ADD 条目
	for _, c := range headClauses {
		subStmt := prefix + " " + c
		if err := d.WithContext(ctx).Exec(subStmt).Error; err != nil && !isIgnorableStatementError(subStmt, err) {
			return true, err
		}
	}
	for _, c := range addClauses {
		subStmt := prefix + " " + c
		if err := d.WithContext(ctx).Exec(subStmt).Error; err != nil && !isIgnorableStatementError(subStmt, err) {
			return true, err
		}
	}
	return true, nil
}

// splitAlterTable 把 `ALTER TABLE [ONLY|IF EXISTS] <表名> <子句…>` 切成
// 「ALTER TABLE <表名>」前缀与逐条子句（顶层逗号切分，引号/括号内不切）。
// 形状识别失败（非 ALTER TABLE、表名缺失、引号未闭合）返回 ok=false——
// 存疑时不做拆分，宁可走整条语句的幂等跳过路径，也不做猜测性拆分。
// 表名原样保留（标识符大小写语义随方言，不改写）。
func splitAlterTable(stmt string) (prefix string, clauses []string, ok bool) {
	s := strings.TrimSpace(stmt)
	const kw = "ALTER TABLE"
	if len(s) < len(kw) || !strings.EqualFold(s[:len(kw)], kw) {
		return "", nil, false
	}
	rest := s[len(kw):]
	for {
		rest = strings.TrimLeft(rest, " \t\r\n")
		if rest == "" {
			return "", nil, false
		}
		nameEnd := 0 // 表名 token 在 rest 中的结束位置（开区间）
		// 引号表名（反引号/双引号/单引号，双写引号为转义）
		if q := rest[0]; q == '`' || q == '"' || q == '\'' {
			nameEnd = 1
			for nameEnd < len(rest) {
				if rest[nameEnd] == q {
					if nameEnd+1 < len(rest) && rest[nameEnd+1] == q {
						nameEnd += 2
						continue
					}
					break
				}
				nameEnd++
			}
			if nameEnd >= len(rest) {
				return "", nil, false // 引号未闭合
			}
			nameEnd++ // 含右引号
		} else {
			// 裸词：ONLY / IF / EXISTS 是表名前的可选修饰（PG ONLY、MariaDB
			// IF EXISTS），其余即表名
			nameEnd = strings.IndexAny(rest, " \t\r\n,")
			if nameEnd < 0 {
				nameEnd = len(rest)
			}
			word := rest[:nameEnd]
			switch {
			case strings.EqualFold(word, "ONLY"),
				strings.EqualFold(word, "IF"),
				strings.EqualFold(word, "EXISTS"):
				rest = rest[nameEnd:]
				continue
			case word == "":
				return "", nil, false
			}
		}
		// 前缀按原句切片（保留修饰词与标识符大小写，不做改写）
		start := len(s) - len(rest)
		return s[:start+nameEnd], splitTopLevelClauses(rest[nameEnd:]), true
	}
}

// splitTopLevelClauses 按顶层逗号把 ALTER 子句列表切成单条（引号与括号内的
// 逗号不切；空片段丢弃）。
// 切分原语单源在 internal/sqltext（#175，带逃逸的正典版——此前本包是裸
// 引号状态机、无反斜杠逃逸处理，与根包 redact 的同语义实现健壮性分叉）：
// 含转义引号的子句（DEFAULT 'it\'s' 等）不再把逃逸后的引号误判为闭引号。
func splitTopLevelClauses(s string) []string {
	parts := sqltext.SplitTopLevel(s, ',')
	out := parts[:0]
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

// isAddClause 报告子句是否 ADD 形态（大小写不敏感：ADD COLUMN/ADD INDEX/
// ADD KEY/ADD CONSTRAINT/ADD PRIMARY…）。
func isAddClause(c string) bool {
	return strings.HasPrefix(strings.ToUpper(strings.TrimSpace(c)), "ADD")
}

// IsIgnorableError 判断异常是否属于「DDL 重复对象」类可忽略错误：
// 建表/建索引/加列已存在、DROP 不存在的对象等（MySQL 错误号 1050/1060/
// 1061/1091 与 PG SQLSTATE 42P07/42P01/42701/42710 类型化主判，英文文案
// 兜底）。
//
// 数据语句的唯一键冲突（PG 23505 / MySQL 1062）**不再**由本函数判为可
// 忽略：它是否可忽略取决于语句形态——仅显式幂等 INSERT（INSERT IGNORE /
// INSERT OR IGNORE / ON CONFLICT / ON DUPLICATE KEY UPDATE）放行，普通
// INSERT/UPDATE/DELETE 的唯一冲突一律视为致命（执行器内部按语句分派见
// isIgnorableStatementError）。这是行为 breaking：此前 23505/1062 对所有
// 语句都跳过。
//
// 判定面两级（#96，对齐根包 IsBusyErr 的结构论证：驱动文案**不是契约**——
// MySQL 驱动升级、PG 本地化 locale（lc_messages 非英语时错误文案整句变型）、
// proxy/中间层改写都会动文案，且文本匹配双向危险：漏匹配让幂等错误中断
// 迁移，过宽匹配让致命错误被静默跳过、schema 缺东西而迁移「成功」）：
//
//  1. 类型化主判（isDDLDuplicateObjectError）：MySQL 错误号与 PG SQLSTATE
//     协议层契约，不受文案漂移影响；
//  2. 文案兜底（最后防线）：下方英文子串表，仅覆盖类型化路径够不到的
//     驱动/方言（如 sqlite 的 "already exists"）。表内容不是契约，
//     驱动改文案后只剩它时判定即退化——不要反向依赖它。
//
// 两级判据都不命中时按致命错误处理（不跳过、显式报错）。
func IsIgnorableError(err error) bool {
	return isDDLDuplicateObjectError(err)
}

// statementKind 语句类别（幂等跳过按类别分派）。
type statementKind int

const (
	stmtData             statementKind = iota // 普通数据语句/其它：不跳过任何错误
	stmtDDL                                   // DDL：仅跳过重复对象类错误
	stmtIdempotentInsert                      // 显式幂等 INSERT：跳过唯一键冲突
)

// isIgnorableStatementError 执行器单源判定：按语句类型限定可忽略错误类别。
//
//   - DDL：只认重复对象类错误（PG 42P07/42P01/42701/42710、MySQL
//     1050/1060/1061/1091 及 DDL 文案）；DDL 遇到唯一等价错误（如
//     CREATE UNIQUE INDEX 撞 23505）不得跳过——
//   - 显式幂等 INSERT（INSERT IGNORE / INSERT OR IGNORE / ON CONFLICT /
//     ON DUPLICATE KEY UPDATE）：只认唯一键冲突（PG 23505 / MySQL 1062 /
//     唯一约束文案）；
//   - 普通 INSERT、UPDATE、DELETE 及其它数据语句：一律不跳过（冲突即失败）。
func isIgnorableStatementError(stmt string, err error) bool {
	if err == nil {
		return false
	}
	switch classifyStatement(stmt) {
	case stmtDDL:
		return isDDLDuplicateObjectError(err)
	case stmtIdempotentInsert:
		return isUniqueConflictError(err)
	default:
		return false
	}
}

// classifyStatement 取语句首关键字分类；跳过前导空白与 SQL 注释。
func classifyStatement(stmt string) statementKind {
	s := trimLeadingSQLComments(stmt)
	switch leadingKeyword(s) {
	case "CREATE", "ALTER", "DROP", "TRUNCATE", "COMMENT", "RENAME", "REINDEX":
		return stmtDDL
	case "INSERT":
		if isIdempotentInsert(stmt) {
			return stmtIdempotentInsert
		}
	}
	return stmtData
}

// trimLeadingSQLComments 去掉语句前导空白与注释（-- / # 行注释、/* */ 块注释）。
func trimLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		switch {
		case strings.HasPrefix(s, "--"), strings.HasPrefix(s, "#"):
			if i := strings.IndexByte(s, '\n'); i >= 0 {
				s = s[i+1:]
				continue
			}
			return ""
		case strings.HasPrefix(s, "/*"):
			end := strings.Index(s[2:], "*/")
			if end < 0 {
				return ""
			}
			s = s[2+end+2:]
		default:
			return s
		}
	}
}

// leadingKeyword 取首个 ASCII 标识符关键字（大写）。
func leadingKeyword(s string) string {
	i := 0
	for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
		i++
	}
	start := i
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '_') {
		i++
	}
	return strings.ToUpper(s[start:i])
}

// isIdempotentInsert 报告 INSERT 是否显式幂等（重复键不会报错/可安全跳过）：
// INSERT IGNORE（含 MySQL 优先级修饰）、INSERT OR IGNORE（SQLite）、
// INSERT ... ON CONFLICT ...（PG/SQLite）、INSERT ... ON DUPLICATE KEY UPDATE
// （MySQL）。引号内字符串/标识符与注释不参与关键字匹配。
func isIdempotentInsert(stmt string) bool {
	tokens := unquotedUpperTokens(stmt)
	if len(tokens) < 2 || tokens[0] != "INSERT" {
		return false
	}
	// INSERT [modifiers...] IGNORE：仅接受 INSERT 后的修饰词前缀
	// （LOW_PRIORITY / DELAYED / HIGH_PRIORITY / OR），避免把表名或列名
	// 恰为 ignore 的普通 INSERT 误判为幂等。
	for i := 1; i < len(tokens); i++ {
		switch tokens[i] {
		case "LOW_PRIORITY", "DELAYED", "HIGH_PRIORITY", "OR":
			continue
		case "IGNORE":
			return true
		default:
			i = len(tokens)
		}
	}
	// ON CONFLICT / ON DUPLICATE KEY UPDATE 子句（任意位置，引号内已剔除）
	for i := 1; i+1 < len(tokens); i++ {
		if tokens[i] != "ON" {
			continue
		}
		if tokens[i+1] == "CONFLICT" {
			return true
		}
		if i+3 < len(tokens) && tokens[i+1] == "DUPLICATE" && tokens[i+2] == "KEY" && tokens[i+3] == "UPDATE" {
			return true
		}
	}
	return false
}

// unquotedUpperTokens 把语句转成去引号/去注释后的大写词元序列：引号内的
// 内容整体丢弃（避免值字面量里的 "ON CONFLICT" 等被当子句关键字）。
func unquotedUpperTokens(stmt string) []string {
	var b strings.Builder
	for i := 0; i < len(stmt); {
		switch {
		case stmt[i] == '-' && i+1 < len(stmt) && stmt[i+1] == '-',
			stmt[i] == '#':
			if j := strings.IndexByte(stmt[i:], '\n'); j >= 0 {
				i += j + 1
			} else {
				i = len(stmt)
			}
			b.WriteByte(' ')
		case stmt[i] == '/' && i+1 < len(stmt) && stmt[i+1] == '*':
			end := strings.Index(stmt[i+2:], "*/")
			if end < 0 {
				i = len(stmt)
			} else {
				i += 2 + end + 2
			}
			b.WriteByte(' ')
		case sqltext.IsQuote(stmt[i]):
			i = sqltext.SkipQuoted(stmt, i) + 1
			b.WriteByte(' ')
		default:
			c := stmt[i]
			if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' {
				b.WriteByte(c)
			} else {
				b.WriteByte(' ')
			}
			i++
		}
	}
	return strings.Fields(strings.ToUpper(b.String()))
}

// pgSQLStater 是 *pgconn.PgError 的局部接口投影：不 import pgx（本模块零
// pg 驱动链接），SQLState() 方法签名与 pgconn.PgError 一致，errors.As 沿
// 错误链命中（gorm/包装层透明）。
type pgSQLStater interface {
	SQLState() string
}

// ignorablePGDDLCodes 是「DDL 重复对象/缺失对象可跳过」的 PostgreSQL SQLSTATE
// 白名单（唯一键冲突 23505 不在此列——数据语句唯一冲突按显式幂等 INSERT 单独
// 判定）：
//
//	42P07 duplicate_table（建表已存在）
//	42P01 undefined_table（DROP 不存在的表/序列）
//	42701 duplicate_column（加列已存在）
//	42710 duplicate_object（CREATE OR REPLACE 之外的重复对象）
var ignorablePGDDLCodes = map[string]bool{
	"42P07": true,
	"42P01": true,
	"42701": true,
	"42710": true,
}

// ignorableMySQLDDLNumbers 是「DDL 重复对象/缺失对象可跳过」的 MySQL 错误号
// 白名单（1062 唯一键冲突不在此列）：
//
//	1050 Table 'x' already exists
//	1060 Duplicate column name
//	1061 Duplicate key name
//	1091 Can't DROP ... ; check that column/key exists
var ignorableMySQLDDLNumbers = map[uint16]bool{
	1050: true,
	1060: true,
	1061: true,
	1091: true,
}

// 唯一键冲突码（仅显式幂等 INSERT 可跳过）：
const (
	pgUniqueViolationSQLState    = "23505"
	mysqlDuplicateEntryErrNumber = 1062
)

var ddlIgnorableNeedles = []string{
	"already exists",
	"duplicate column name",
	"duplicate key name",
	"unknown index",
	"check that column/key exists",
	"check that it exists",
	"duplicate table",
	"duplicate index",
	"relation already exists",
	"already been created",
}

var uniqueConflictNeedles = []string{
	"duplicate entry",
	"duplicate key",
	"unique constraint failed",
}

// isDDLDuplicateObjectError 判断 err 是否为 DDL 重复/缺失对象类错误。
func isDDLDuplicateObjectError(err error) bool {
	if err == nil {
		return false
	}
	var pg pgSQLStater
	if errors.As(err, &pg) && ignorablePGDDLCodes[pg.SQLState()] {
		return true
	}
	if n, ok := mysqlErrorNumber(err); ok && ignorableMySQLDDLNumbers[n] {
		return true
	}
	return containsAnyNeedle(err.Error(), ddlIgnorableNeedles)
}

// isUniqueConflictError 判断 err 是否为唯一键冲突（只在显式幂等 INSERT 上放行）。
func isUniqueConflictError(err error) bool {
	if err == nil {
		return false
	}
	var pg pgSQLStater
	if errors.As(err, &pg) && pg.SQLState() == pgUniqueViolationSQLState {
		return true
	}
	if n, ok := mysqlErrorNumber(err); ok && n == mysqlDuplicateEntryErrNumber {
		return true
	}
	return containsAnyNeedle(err.Error(), uniqueConflictNeedles)
}

func containsAnyNeedle(msg string, needles []string) bool {
	lower := strings.ToLower(msg)
	for _, needle := range needles {
		if strings.Contains(lower, needle) {
			return true
		}
	}
	return false
}

// mysqlErrorNumber 沿 errors 链（含 Unwrap() []error 的多路树）查找
// github.com/go-sql-driver/mysql 的 *MySQLError 并返回其错误号。
//
// MySQLError 以**导出字段** Number uint16（而非方法）暴露错误码——局部接口
// 断言够不到，按「指针结构体、类型名 MySQLError、Number 字段 uint16」的
// 形状经反射读取（只读形状，不 import 驱动包、不做任何驱动调用，保持本模块
// 零驱动链接的口径）。
func mysqlErrorNumber(err error) (uint16, bool) {
	for err != nil {
		if n, ok := mysqlErrorNumberOne(err); ok {
			return n, true
		}
		switch x := err.(type) {
		case interface{ Unwrap() error }:
			err = x.Unwrap()
		case interface{ Unwrap() []error }:
			for _, sub := range x.Unwrap() {
				if n, ok := mysqlErrorNumber(sub); ok {
					return n, true
				}
			}
			return 0, false
		default:
			return 0, false
		}
	}
	return 0, false
}

// mysqlErrorNumberOne 对单个错误值做形状判定并读取 Number 字段。
func mysqlErrorNumberOne(err error) (uint16, bool) {
	v := reflect.ValueOf(err)
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return 0, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct || v.Type().Name() != "MySQLError" {
		return 0, false
	}
	f := v.FieldByName("Number")
	if f.IsValid() && f.Kind() == reflect.Uint16 {
		return uint16(f.Uint()), true
	}
	return 0, false
}

// SplitOption 配置 SplitStatements 的词法策略（#417）。
type SplitOption func(*splitConfig)

type splitConfig struct {
	backslashEscapes bool
}

// WithDialect 按目标方言选择字符串字面量转义策略（#417）：
//   - mysql / mariadb：开启反斜杠转义（`'it\'s'` 内嵌引号不闭合，MySQL 语义）；
//   - 其余（postgres / postgre / sqlite 及缺省）：关闭反斜杠转义——标准 SQL
//     下反斜杠是普通字符（PG standard_conforming_strings=on 默认），`'C:\'`
//     的闭引号正常闭合，不会吞并后续语句。
func WithDialect(dialect string) SplitOption {
	d := strings.ToLower(strings.TrimSpace(dialect))
	return func(c *splitConfig) {
		c.backslashEscapes = strings.HasPrefix(d, "mysql") || strings.HasPrefix(d, "mariadb")
	}
}

// SplitStatements 把 SQL 文件切成单条语句。
//
// 规则（与 Spring 复刻消费方 splitStatements 同规则）：
//   - `--` 行注释、`/* */` 块注释被剥离（随语句一起丢弃）
//   - 单引号 / 双引号 / 反引号内的分号不切分
//   - 反斜杠转义引号仅在 WithDialect("mysql"/"mariadb") 下生效；缺省按标准
//     SQL 口径把反斜杠当字面量（PG 标准串 `'C:\'` 的闭引号正常闭合，#417）
//   - 未闭合的引号 fail-closed 返回 error（与未闭合块注释 #230 同口径，不再
//     静默吞并到文件尾）
//   - 以 `;` 结尾为一条语句；空语句丢弃
//
// RunContext 经 WithDialect(opts.Target) 自动按目标方言分派。
//
// ⚠️ 不支持 DELIMITER / 存储过程脚本（#104，见包文档「已知局限」）：
// 没有 DELIMITER 状态机，过程体内的分号会被当作语句终止符逐条拆出。
func SplitStatements(content string, opts ...SplitOption) ([]string, error) {
	cfg := splitConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	var statements []string
	var code strings.Builder

	runes := []rune(content)
	i := 0
	for i < len(runes) {
		c := runes[i]
		next := rune(0)
		if i+1 < len(runes) {
			next = runes[i+1]
		}

		switch {
		case c == '-' && next == '-':
			// 行注释：跳过到行尾
			for i < len(runes) && runes[i] != '\n' {
				i++
			}
		case c == '/' && next == '*':
			// 块注释：跳到 */；未闭合 = 脚本面不完整 ⇒ fail-closed（#230：
			// 此前游标静默推到文件尾，剩余语句既不进 code 也不报错，
			// 迁移报成功、schema 半成品）
			i += 2
			closed := false
			for i < len(runes) {
				if runes[i] == '*' && i+1 < len(runes) && runes[i+1] == '/' {
					i += 2
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, bizerrors.Newf("未闭合的块注释 /*(第 %d 列附近)——脚本不完整,拒绝执行", i)
			}
			// 剥离块注释不得把两侧词元粘连（`SELECT/*c*/1` → `SELECT1`）：
			// 补一个空白保住词元边界（行注释保留其后的换行，天然有分隔）。
			code.WriteRune(' ')
		case c == '\'' || c == '"' || c == '`':
			// 引号内原样保留
			quote := c
			start := i
			code.WriteRune(c)
			i++
			closed := false
			for i < len(runes) {
				if cfg.backslashEscapes && runes[i] == '\\' && i+1 < len(runes) {
					code.WriteRune(runes[i])
					code.WriteRune(runes[i+1])
					i += 2
					continue
				}
				code.WriteRune(runes[i])
				if runes[i] == quote {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				return nil, bizerrors.Newf("未闭合的 %c 引号(第 %d 列附近)——脚本不完整,拒绝执行", quote, start+1)
			}
		case c == ';':
			if strings.TrimSpace(code.String()) != "" {
				statements = append(statements, code.String())
			}
			code.Reset()
			i++
		default:
			code.WriteRune(c)
			i++
		}
	}
	if strings.TrimSpace(code.String()) != "" {
		statements = append(statements, code.String())
	}
	return statements, nil
}
