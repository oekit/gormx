package gormrepo

import (
	"regexp"
	"strings"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/crud"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// compile-time:确保本包实现 crud 仓储接口与事务能力接口。
var (
	_ crud.Repository[int, int64]   = (*GormRepository[int, int64])(nil)
	_ crud.TxRepository[int, int64] = (*GormRepository[int, int64])(nil)
)

// ApplyQuery 将 crud.Query 以完整语句形态（分页 + 排序 + 悲观锁）
// 应用到 gorm.DB。
//
// 排序稳定性（#269）：Page != nil 且未显式 Order 时，若 db 已绑定模型
// （db.Model(...)，如 Repository.List 内部所做），按模型主键注入
// ORDER BY <主键> DESC 的确定性 tiebreaker——与 gormx.Paginate 的 #95
// 同一口径。db 未绑定模型、主键不可解析（显式 Table 的 join/扫描形态）、
// 或语句带 GROUP BY（#414：分组结果的主键不在分组列中，PG/MySQL
// ONLY_FULL_GROUP_BY 下直接非法）时**保持原语句不注入**：这类查询必须由
// 调用方自带稳定排序。
func ApplyQuery(db *gorm.DB, q *crud.Query) *gorm.DB {
	return applySpec(db, q.Spec(), applyOptions{withPaging: true})
}

// applyQueryWithScope 同 ApplyQuery，另把仓储查询装饰器的 scope 套到
// Preload 关联查询上（#450，仓储内部用；ApplyQuery 是包级函数没有 decorator）。
func applyQueryWithScope(db *gorm.DB, q *crud.Query, scope func(*gorm.DB) *gorm.DB) *gorm.DB {
	return applySpec(db, q.Spec(), applyOptions{withPaging: true, preloadScope: scope})
}

// applyOptions 控制语句形态的内部选项。
type applyOptions struct {
	// withPaging 是否应用 Offset/Limit。
	withPaging bool
	// forCount 计数语句形态：跳过分页/排序/悲观锁。
	forCount bool
	// keepGroup 配合 forCount 使用：保留 GroupBy（供子查询对分组结果计数）。
	keepGroup bool
	// preloadScope 套到 Preload 关联查询上的行级 scope（#450）：gorm 的
	// Preload 回调另起独立 Statement 执行关联查询、不经过 scopedDB；nil 表示
	// 无（缺省/passthrough）。
	preloadScope func(*gorm.DB) *gorm.DB
}

// countStatement 构建计数用语句：
//   - 跳过分页（Count 不能带 LIMIT/OFFSET，否则 OFFSET 跳过聚合行）
//   - 跳过排序（对计数无意义）
//   - 跳过悲观锁（FOR UPDATE 不允许出现在派生表中，且计数无需锁行）
//   - keepGroup=true 时保留 GroupBy（子查询计数形态）；
//     keepGroup=false 时剔除 GroupBy（GroupBy 会让 COUNT(*) 按组聚合，
//     GORM 只读第一行 → total 变成第一组的行数）
func countStatement(db *gorm.DB, q *crud.Query, keepGroup bool, preloadScope func(*gorm.DB) *gorm.DB) *gorm.DB {
	return applySpec(db, q.Spec(), applyOptions{forCount: true, keepGroup: keepGroup, preloadScope: preloadScope})
}

// ilikeMySQLPattern 匹配单个 ILIKE 叶子谓词 `<field> ILIKE ?`（field 为
// crud 标识符白名单形态，可带表限定点号）。
var ilikeMySQLPattern = regexp.MustCompile(`([A-Za-z_][A-Za-z0-9_.]*) ILIKE \?`)

// rewriteILikeMySQL 把 ILIKE 谓词改写为 MySQL 等价形态（#234）：
// `<field> ILIKE ?` → `LOWER(<field>) LIKE LOWER(?)`。大小写不敏感语义
// 等价；值仍走占位符参数化（LOWER 包住占位符，绑定值原样传入）。片段由
// crud 白名单生成：#413 起按叶子逐个改写——WhereGroup/OrGroup 的组合片段
// `(title ILIKE ? OR memo ILIKE ?)` 里每个 ILIKE 都被替换，括号结构与其余
// 条件/占位符原样保留（旧实现只取第一个匹配并丢弃其后整段，组合片段变成
// 不闭合的 `LOWER((title) LIKE LOWER(?)`）；无 ILIKE 时原样返回。
func rewriteILikeMySQL(query string) string {
	return ilikeMySQLPattern.ReplaceAllString(query, "LOWER($1) LIKE LOWER(?)")
}

// applySpec 按 opts 将 QuerySpec 翻译为 gorm.DB 语句。
// 用户条件（AND 链 + OR 链）整体渲染为**单个带括号的 WHERE 表达式**
// （值全部占位符参数化，片段由根包白名单生成）：
//
//   - #234：ILIKE 方言分派——crud.Query 是存储后端无关的构建器，ILIKE 在
//     白名单里按中性片段渲染；PostgreSQL/SQLite 原生支持，MySQL 没有
//     ILIKE（裸拼直接语法错）。此处是唯一知道方言的消费点：MySQL 下改写为
//     LOWER(field) LIKE LOWER(?)（语义等价的大小写不敏感匹配，占位符参数
//     原样保留）。SQLite/PG 及未知方言原样透传。
//   - #426：不再逐条 Where/Or 平铺进 GORM——clause.Where 对多 exprs 平铺
//     拼接，Or 会与并存的隔离 scope（tenant_id = ?）形成
//     `name = ? OR code = ? AND tenant_id = ?` / `tenant_id = ? OR code = ?`
//     ⇒ 跨租户读/改/删旁路。包成一组后恒为 `tenant AND (user-group)`；
//     SQL 内部优先级 (Conds) OR (OrConds) 与既有全局 Or 语义一致。
func applySpec(db *gorm.DB, spec crud.QuerySpec, opts applyOptions) *gorm.DB {
	mysql := db != nil && db.Dialector != nil && db.Name() == "mysql"
	if cond, args, ok := buildUserConditions(spec, mysql); ok {
		db = db.Where(cond, args...)
	}

	// 应用预加载
	//
	// #450：仓储的查询装饰器只作用于主语句；gorm 的 Preload 回调用独立
	// Statement 执行关联查询，不经过 scopedDB，关联行没有行级过滤（调用方
	// 数据里的外键指向他租户行即可经任何带 Preload 的列表页读出整行数据）。
	// preloadScope 非空时把同一 scope 组合进关联查询（gorm 的 preload 对
	// func(*gorm.DB)*gorm.DB 形态的 cond 逐个套用，调用方原始 conds 原样跟
	// 在后面，组合而非覆盖）；点分嵌套路径的每一层前缀同样套 scope（中间层
	// 已声明条件则合并），同一 assoc 只调一次 Preload（gorm 对重复 key 报错）。
	if opts.preloadScope == nil {
		for _, p := range spec.Preloads {
			db = db.Preload(p.Assoc, p.Args...)
		}
	} else {
		type preloadSpec struct {
			assoc string
			args  []any
		}
		items := make([]preloadSpec, 0, len(spec.Preloads))
		idx := make(map[string]int, len(spec.Preloads))
		add := func(assoc string, args ...any) {
			if i, ok := idx[assoc]; ok {
				items[i].args = append(items[i].args, args...)
				return
			}
			idx[assoc] = len(items)
			items = append(items, preloadSpec{assoc: assoc, args: append([]any(nil), args...)})
		}
		for _, p := range spec.Preloads {
			parts := strings.Split(p.Assoc, ".")
			for i := 1; i < len(parts); i++ {
				add(strings.Join(parts[:i], "."), opts.preloadScope)
			}
			leafArgs := make([]any, 0, len(p.Args)+1)
			leafArgs = append(leafArgs, opts.preloadScope)
			leafArgs = append(leafArgs, p.Args...)
			add(p.Assoc, leafArgs...)
		}
		for _, it := range items {
			db = db.Preload(it.assoc, it.args...)
		}
	}

	// 应用字段选择
	//
	// **计数语句不应用 Selects**：GORM 的 Count 在 Statement.Selects 非空时
	// 生成 `COUNT(<列>)` 而不是 `count(*)` ⇒
	//   - 该列为 NULL 的行被漏计（实测：3 行含 1 行 name IS NULL ⇒ total 报 2）；
	//   - 列名写错时直接 SQL 报错 "no such column"，计数整体失败。
	// 计数的语义是"行数"，与查哪些列无关 ⇒ 计数路径一律丢弃 Selects。
	if len(spec.Selects) > 0 && !opts.forCount {
		db = db.Select(spec.Selects)
	}

	// 应用字段排除
	if len(spec.Omits) > 0 {
		db = db.Omit(spec.Omits...)
	}

	// 应用分组
	if spec.GroupBy != "" && (!opts.forCount || opts.keepGroup) {
		db = db.Group(spec.GroupBy)
	}

	if !opts.forCount {
		// 应用排序
		for _, order := range spec.Orders {
			db = db.Order(order)
		}

		// 应用分页
		if opts.withPaging && spec.Page != nil {
			db = db.Offset(spec.Page.Offset()).Limit(spec.Page.Limit())
			// #269：未显式排序时 OFFSET/LIMIT 无全序保证（计划变化/并发写会
			// 让跨页行重复或丢失）。对齐 gormx.Paginate 的 #95 口径注入主键
			// DESC tiebreaker；schema 不可解析时保持现状（见 helper 注释）。
			if len(spec.Orders) == 0 {
				db = applyPagingTiebreak(db)
			}
		}

		// 应用悲观锁
		if spec.ForUpdate {
			db = db.Clauses(clause.Locking{Strength: "UPDATE"})
		}
	}

	return db
}

// buildUserConditions 把 spec.Conds（AND 链）与 spec.OrConds（OR 链）按原顺序
// 拼成一个带括号的条件组，占位符参数按同序收集（#426）。无任何用户条件时
// 返回 ok=false（不向 WHERE 追加表达式）。
func buildUserConditions(spec crud.QuerySpec, mysql bool) (string, []any, bool) {
	var b strings.Builder
	var args []any
	appendList := func(conds []crud.Condition, sep string) {
		for _, c := range conds {
			q := c.Query
			if mysql {
				q = rewriteILikeMySQL(q)
			}
			if b.Len() > 0 {
				b.WriteString(sep)
			}
			b.WriteString(q)
			args = append(args, c.Args...)
		}
	}
	appendList(spec.Conds, " AND ")
	appendList(spec.OrConds, " OR ")
	if b.Len() == 0 {
		return "", nil, false
	}
	return "(" + b.String() + ")", args, true
}

// applyPagingTiebreak 在分页语句未显式排序时注入 ORDER BY <主键> DESC 的
// 确定性 tiebreaker（#269，对齐 gormx.Paginate 的 #95 口径）：OFFSET/LIMIT
// 没有 ORDER BY 时 SQL 语义上是**未定义顺序**，同一查询两次执行的页内容
// 都可能漂移，跨页边界行重复或丢失（对账/导出静默不一致）。
//
// 模型取自 Statement.Model（其次 Dest）。调用方未绑定模型、或模型无主键
// （显式 Table 的 join/扫描形态）时**保持原语句不注入**——这类查询必须由
// 调用方自带稳定排序，与 pagination.go 的文档化契约一致。解析失败是
// 「排序增强不可用」而非查询失败，故显式忽略 error 并原样返回（此处是
// 语义分支而非 `_` 丢弃；上抛会把增强不可用放大成整个查询失败）。
func applyPagingTiebreak(db *gorm.DB) *gorm.DB {
	st := db.Statement
	if st == nil || hasGroupByClause(db) {
		return db
	}
	model := st.Model
	if model == nil {
		model = st.Dest
	}
	if model == nil {
		return db
	}
	col, err := gormx.PrimaryKeyColumn(db, model)
	if err != nil {
		return db
	}
	return db.Order(clause.OrderByColumn{Column: clause.Column{Name: col}, Desc: true})
}

// hasGroupByClause 报告语句是否已带 GROUP BY 子句。分组语句的主键不在分组
// 列中，注入 ORDER BY <主键> 在 PG / MySQL（默认 ONLY_FULL_GROUP_BY）下是
// 服务端语法/语义错误（sqlite 宽容，模块内 sqlite 测试测不到）——#414：带
// GROUP BY 时跳过主键 tiebreaker，分组结果排序由调用方显式给分组列排序。
func hasGroupByClause(db *gorm.DB) bool {
	st := db.Statement
	if st == nil {
		return false
	}
	c, ok := st.Clauses[clause.GroupBy{}.Name()]
	if !ok {
		return false
	}
	if gb, isGroup := c.Expression.(clause.GroupBy); isGroup {
		return len(gb.Columns) > 0 || len(gb.Having) > 0
	}
	return c.Expression != nil
}
