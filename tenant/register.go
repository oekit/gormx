// register.go —— GORM 回调注册面（#225）。

package tenant

import (
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"weak"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// registered 已注册实例登记（key = weak.Pointer[gorm.DB]，#415）。GORM 的
// 回调 Register 对重名不报错（追加后重编译，重复谓词静默叠加）——双重注册
// fail-loud 由本包自管：同一 *gorm.DB 注册两次返回 error。
//
// 键用弱引用而非 *gorm.DB 本身：强键会让 Close 后已无调用方引用的实例永远
// 不可 GC（每租户/每工作区开一个库再注册的动态建库形态逐实例泄漏 *gorm.DB
// 与底层 sql.DB 池）；弱键不阻止回收，并配 runtime.AddCleanup 在实例不可达
// 后清掉登记项。
var registered sync.Map

// ErrAlreadyRegistered 同一 *gorm.DB 重复注册租户回调时返回。
var ErrAlreadyRegistered = errors.New("gormx/tenant: 该 *gorm.DB 已注册租户回调")

// RegisterOption 注册选项（命名总则：XxxOption，防多包 co-import 冲突）。
type RegisterOption func(*registerConfig)

type registerConfig struct {
	column         string // 租户列名（默认 tenant_id）
	softDelete     bool   // 是否同时注入 deleted_at IS NULL 谓词（默认开）
	callbackPrefix string // 回调名前缀（默认 gormx:tenant）
}

// WithColumn 指定租户列名（默认 "tenant_id"）。非空约束：列名经 LookUpField
// 匹配模型字段，拼错表现为「谓词从不注入」——建议配合 Register 后的一条
// 冒烟断言（带租户列的表查询结果符合预期）。
func WithColumn(name string) RegisterOption {
	return func(c *registerConfig) {
		if name != "" {
			c.column = name
		}
	}
}

// WithSoftDeletePredicate 开关软删除谓词注入（默认开）。关掉用于宿主已有
// 自己的软删除方案（如 gormx.IntSoftDelete 字段类型法）不想叠加谓词的场景。
func WithSoftDeletePredicate(on bool) RegisterOption {
	return func(c *registerConfig) {
		c.softDelete = on
	}
}

// WithCallbackPrefix 指定 GORM 回调名前缀（默认 "gormx:tenant"）。同一进程
// 多库实例各注册一次时保持缺省即可（回调名挂在 *gorm.DB 实例上，不跨实例
// 冲突）；只有自定义回调编排与缺省名撞车时才需要改。
func WithCallbackPrefix(prefix string) RegisterOption {
	return func(c *registerConfig) {
		if prefix != "" {
			c.callbackPrefix = prefix
		}
	}
}

// tenantScopeSchema 返回可用于租户谓词注入判定的 schema；返回 nil 表示当前
// 语句不可安全判定，调用方必须 fail-closed：
//
//   - Statement.Schema 为 nil：裸 Table(...).Update(map)/Create(map) 等无模型
//     语句无法知道目标表是否有租户列，放行即跨租户改删旁路；
//   - 显式 Table 与 schema 表不一致：Model(&Global{}).Table("tenant_rows") 借用
//     无租户列的全局模型 schema 指向租户表，按 schema 判定会误判为全局表而
//     跳过注入。
//
// 两者都只能由调用方显式 WithoutScope(ctx) 逃生门放行。
func tenantScopeSchema(tx *gorm.DB) *schema.Schema {
	if tx == nil || tx.Statement == nil || tx.Statement.Schema == nil {
		return nil
	}
	sc := tx.Statement.Schema
	if tx.Statement.Table == "" || !sameTableName(tx.Statement.Table, sc.Table) {
		return nil
	}
	return sc
}

// sameTableName 比较 GORM Statement.Table 与 schema.Table（忽略 schema 前缀、
// 引号与大小写差异）。schema 不可解析/显式别名等存疑形态按不一致处理——
// 宁可 fail-closed 要求 WithoutScope，也不放过跨租户旁路。
func sameTableName(stmtTable, schemaTable string) bool {
	a := lastTableSegment(stmtTable)
	b := lastTableSegment(schemaTable)
	a = strings.Trim(a, "\"`")
	b = strings.Trim(b, "\"`")
	return a != "" && strings.EqualFold(a, b)
}

func lastTableSegment(name string) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name
}

// groupedExpr 把一组既有 WHERE 表达式整体括成 `(...)`：内部按
// clause.Where.Build 的同一语义渲染（保留 AND/OR 优先级与首条 Or 换位规则）。
type groupedExpr struct {
	inner clause.Expression
}

func (g groupedExpr) Build(builder clause.Builder) {
	// builder.WriteByte 的 error 返回在 clause.Builder 上仅为接口签名（实际不会
	// 失败）；仍显式判错以满足 errcheck 与代码模式门禁。
	if err := builder.WriteByte('('); err != nil {
		return
	}
	g.inner.Build(builder)
	if err := builder.WriteByte(')'); err != nil {
		return
	}
}

// prependScopedPredicates 把安全谓词（tenant_id = ?、deleted_at IS NULL）放到
// WHERE 最前，并把既有用户条件整体包成一个括号组（#426）。
//
// 此前经 AddClause 追加在用户 exprs 之后：GORM 的 clause.Where 对多 exprs 平铺
// 拼接，用户带任意 `.Or(...)` 时租户谓词被 OR 化——
// `note = 'a' OR code = 99 AND tenant_id = 'acme'`（按优先级解析为
// `(note='a') OR (code=99 AND tenant_id='acme')`，globex 行泄漏）甚至
// `tenant_id = 'acme' OR code = 5`（仅一个 Or 时谓词被换位并入 OR 链，UPDATE/
// DELETE 命中跨租户行）。包组后恒为
// `tenant AND (user-conditions) AND deleted_at IS NULL`。
func prependScopedPredicates(stmt *gorm.Statement, preds []clause.Expression) {
	exprs := append([]clause.Expression(nil), preds...)
	name := clause.Where{}.Name()
	if cl, ok := stmt.Clauses[name]; ok {
		if existing := cl.Expression; existing != nil {
			if w, isWhere := existing.(clause.Where); isWhere {
				if len(w.Exprs) > 0 {
					exprs = append(exprs, groupedExpr{inner: w})
				}
			} else {
				exprs = append(exprs, groupedExpr{inner: existing})
			}
		}
		cl.Expression = clause.Where{Exprs: exprs}
		stmt.Clauses[name] = cl
		return
	}
	stmt.AddClause(clause.Where{Exprs: exprs})
}

// failNoTenant 把 ErrNoTenant 写入 tx（回调无返回通道；AddError 写后当前
// 回调 return 即可终止本回调）。
func failNoTenant(tx *gorm.DB) {
	if err := tx.AddError(ErrNoTenant); err != nil {
		return
	}
}

// emptyRowQuery 是 Row 链 fail-closed 时交给调用方 .Scan 的空结果查询：派生表
// 带别名在 SQLite/PostgreSQL/MySQL 均合法，WHERE 1 = 0 恒无行。
const emptyRowQuery = "SELECT NULL FROM (SELECT 1) AS gormx_tenant_empty WHERE 1 = 0"

// failClosedRow 让 Row() 在租户回调 fail-closed 后仍返回非 nil *sql.Row（#421）。
// gorm 的 Row() 只在 Statement.Dest 是 *sql.Row 时返回它；回调报错后
// callbacks.RowQuery 见 db.Error != nil 直接跳过、Dest 保持非 *sql.Row，Row()
// 于是返回 nil，调用方照 GORM 文档写法紧接 .Scan/.Err 即 nil 解引用 panic。
// 这里用空结果查询取得真实 *sql.Row：.Scan 返回 sql.ErrNoRows、不 panic、
// 不读取任何数据；ErrNoTenant 仍在 db.Error 上可诊断。DryRun 下 gorm 的
// Row() 本就返回 nil（并记 ErrDryRunModeUnsupported），不在此发查询。
func failClosedRow(tx *gorm.DB) {
	st := tx.Statement
	if st == nil || st.ConnPool == nil || tx.DryRun {
		return
	}
	row := st.ConnPool.QueryRowContext(st.Context, emptyRowQuery)
	if row == nil {
		return
	}
	// 先自扫一次拿 ErrNoRows 并立即关闭底层 rows 释放连接；再交给调用方的
	// .Scan 仍是 sql.ErrNoRows（与普通 Row() 被 Scan 两次同形态）。
	// 自扫的 ErrNoRows 是预期结果；连接/上下文级错误也不在此覆盖 ErrNoTenant，
	// Dest 已就位后调用方紧随的 .Scan 会再次拿到同一错误。
	scanErr := row.Scan(new(any))
	st.Dest = row
	if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		return
	}
}

// singleRowQuery 报告当前 Row 回调链来自 Row()（true）还是 Rows()（false）：
// gorm 的 Row() 设 Setting "rows"=false、Rows() 设 true（callbacks.RowQuery
// 同口径；缺失时按单行处理）。只有 Row() 需补非 nil *sql.Row，Rows() 的
// fail-closed 保持既有 (nil, ErrNoTenant) 语义。
func singleRowQuery(tx *gorm.DB) bool {
	v, ok := tx.Get("rows")
	if !ok {
		return true
	}
	isRows, ok := v.(bool)
	return !ok || !isRows
}

// rawRowStatement 报告当前 Row 回调链是否为调用方自写 SQL 的 Raw 形态：Schema
// 缺失且 Statement.SQL 非空（#467）。gorm 的 Raw 只把 SQL 文本写进
// Statement.SQL；Scan 经 Rows() 走 Row 回调链且执行前不解析 Dest ⇒ Schema 必为
// nil。非 Raw 形态（如 Table(...).Where(...).Row()，SQL 文本为空）不在此列。
func rawRowStatement(tx *gorm.DB) bool {
	st := tx.Statement
	return st != nil && st.Schema == nil && st.SQL.Len() > 0
}

// rawRowAllowed 报告 Raw 形态的 Row 链是否放行（#467）：ctx 显式 WithoutScope
// 或已声明合法租户即放行——裸 SQL 调用方自负租户条件（包文档既有治理口径，
// 与 Raw+Find 一致）；ctx 未声明租户仍以 ErrNoTenant fail-closed（绝不静默
// 回落 Default 桶或全可见）。
func rawRowAllowed(tx *gorm.DB) bool {
	if !rawRowStatement(tx) {
		return false
	}
	if ScopeSkipped(tx.Statement.Context) {
		return true
	}
	_, ok := FromContext(tx.Statement.Context)
	return ok
}

// rollbackCallbacks 逆序摘除本次 Register 已触达的回调并清 registered 登记。
// 注册中途失败若不清理：registered 仍占位导致后续重试恒 ErrAlreadyRegistered，
// 且已挂上的 Query/Update/Delete 回调构成半注册状态（隔离面不完整却已生效）。
func rollbackCallbacks(db *gorm.DB, removals []func() error, cause error) error {
	var errs []error
	for i := len(removals) - 1; i >= 0; i-- {
		if err := removals[i](); err != nil {
			errs = append(errs, err)
		}
	}
	registered.Delete(weak.Make(db))
	if cleanupErr := errors.Join(errs...); cleanupErr != nil {
		return errors.Join(cause, fmt.Errorf("gormx/tenant: 回滚已注册回调失败: %w", cleanupErr))
	}
	return cause
}

// Register 把租户强制注入回调注册到给定 *gorm.DB（每库实例一次）。注册
// 失败（重名等）返回 error——回调缺失 = 租户隔离静默失效，必须 fail-loud
// 拒绝半注册状态启动；注册中途失败会摘除已注册回调并撤销登记，允许重试。
//
// 注入面：Query/Row（Row()/Rows() 走独立的 gorm:row 回调链，#411）/
// Update/Delete（表模型带租户列 ⇒ 谓词无条件注入；显式 WithoutScope(ctx)
// 跳过；ctx 未声明租户且未 WithoutScope ⇒ 回调以 ErrNoTenant 失败，绝不
// 静默回落 Default）；Schema 缺失（裸 Table(...) 操作 map 等）或显式 Table
// 与模型 schema 表不一致时同样 fail-closed 报 ErrNoTenant（除非
// WithoutScope）；Create（tenant_id 零值从 ctx 回填，显式写入优先；支持单
// 结构体、批量 slice 与 map 形态，#412；ctx 无租户同样 ErrNoTenant，除非
// WithoutScope）。软删除谓词（deleted_at IS NULL）随软删除开关一并注入。
//
// upsert 更新面（#448）：Save 的「UPDATE 0 行后回退 Create」与显式
// OnConflict{UpdateAll/DoUpdates}.Create 会改写已存在行——冲突行属他租户时
// 由 ON CONFLICT 的 DO UPDATE WHERE 注入的租户谓词拦下（0 行、不改写）；
// DoNothing 不改写既有行不受影响；MySQL 方言（ON DUPLICATE KEY UPDATE 无
// WHERE）直接以 ErrUpsertUnsupported fail-closed（WithoutScope 放行）。
//
// JOIN 式预加载面（#462）：Joins/InnerJoins 按关联名声明的 JOIN（含嵌套
// A.B）逐段解析关联 schema，目标表带租户列即把 tenant_id 谓词（含软删除
// 谓词）并入该 JOIN 的 ON 条件（LEFT JOIN 下他租户关联为 nil、与 Preload
// 一致；InnerJoins 等价于按关联表过滤）。裸 SQL 形态的 JOIN
// （Joins("LEFT JOIN parents p ON ...")）是调用方自己写的 SQL，关联表不在
// 谓词面内。
//
// 子查询面（#451）：当 *gorm.DB 作为占位实参传入外层查询（Where("id IN (?)",
// sub)）时，gorm 用全新 Statement 现场执行内层链且不回传其错误——子链
// 必须自带租户上下文（db.WithContext(ctx) 或 [Subquery] 构造），否则内层
// ErrNoTenant 被吞、子查询退化为 IN () 而外层 err=nil 静默 0 行（见
// tenant 包文档的同一说明与 Subquery godoc）。
//
// Row() fail-closed 形态（#421）：Row 链以 ErrNoTenant 失败时 Row() 仍返回
// 非 nil *sql.Row——其 .Scan 返回 sql.ErrNoRows（不 panic、不读任何数据），
// ErrNoTenant 仍在链上 db.Error（如 q := db...; row := q.Row(); q.Error）。
// Rows() 保持返回 (nil, ErrNoTenant)。
//
// 查询面软删除（#468）：表模型带 gorm.DeletedAt 时 gorm 自身注入的
// deleted_at IS NULL 不受 DeletedIncluded 影响——Query/Row 链在
// WithDeleted(ctx) 时把语句置为 Unscoped，单独 WithDeleted 的查询即包含软删
// 行；Update/Delete 不置 Unscoped（WithDeleted 不改变软删写语义）。
//
// Row 链的 Raw 形态（#467）：Raw+Scan/Raw+Row/Rows() 在 ctx 已声明合法租户
// （或 WithoutScope）时放行、SQL 原样执行（与 Raw+Find 同口径，裸 SQL 站点的
// 租户条件须手工拼）；ctx 未声明租户仍以 ErrNoTenant fail-closed，非 Raw 的
// Schema 缺失（Table(...).Where(...).Row()）维持 ErrNoTenant。
func Register(db *gorm.DB, opts ...RegisterOption) error {
	if db == nil {
		return errors.New("gormx/tenant: Register 需要非 nil *gorm.DB")
	}
	key := weak.Make(db)
	if _, dup := registered.LoadOrStore(key, struct{}{}); dup {
		return ErrAlreadyRegistered
	}
	// 实例不可达后摘除弱键登记（清理函数只捕获弱指针，不反向钉住 db）。
	runtime.AddCleanup(db, func(k weak.Pointer[gorm.DB]) { registered.Delete(k) }, key)
	cfg := registerConfig{column: "tenant_id", softDelete: true, callbackPrefix: "gormx:tenant"}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}

	scope := func(tx *gorm.DB) {
		if ScopeSkipped(tx.Statement.Context) {
			return
		}
		sc := tenantScopeSchema(tx)
		if sc == nil {
			failNoTenant(tx)
			return
		}
		if sc.LookUpField(cfg.column) == nil {
			return // 全局基础设施表：无租户列，不受影响
		}
		tenantID, ok := FromContext(tx.Statement.Context)
		if !ok {
			failNoTenant(tx)
			return
		}
		// #452：谓词列名带表限定（schema 表名，tenantScopeSchema 已解析出
		// 来的 sc.Table）——裸列名 `tenant_id` 在主查询 JOIN 另一张同带
		// 租户列的表时撞名，SQL 直接报 ambiguous column name（行为还随关联
		// 表有没有租户列漂移）。软删除谓词 deleted_at 同形态同风险，一并限定。
		// 显式别名/存疑形态在 tenantScopeSchema 已按不一致 fail-closed，不受影响。
		preds := []clause.Expression{
			clause.Eq{Column: clause.Column{Name: cfg.column, Table: sc.Table}, Value: tenantID},
		}
		if cfg.softDelete && sc.LookUpField("deleted_at") != nil && !DeletedIncluded(tx.Statement.Context) {
			preds = append(preds, clause.Eq{Column: clause.Column{Name: "deleted_at", Table: sc.Table}, Value: nil})
		}
		prependScopedPredicates(tx.Statement, preds)
		// #462：JOIN 式预加载（Joins("Parent")）的关联表同样要带租户谓词，
		// 否则外键指向他租户的子行会把他租户父行字段读进本租户结果（Preload
		// 已隔离、Joins 此前完全没有约束）。裸 SQL JOIN 不在谓词面内。
		injectTenantJoinPredicates(tx.Statement, sc, cfg.column, tenantID, cfg.softDelete && !DeletedIncluded(tx.Statement.Context))
	}

	// #468：WithDeleted(ctx) 的 godoc 承诺「查询包含软删除行」——但表模型带
	// gorm.DeletedAt 时 gorm 自身会在 BuildQuerySQL 期经 Schema.QueryClauses
	// 注入一份独立的 deleted_at IS NULL，不受 tenant 的 DeletedIncluded 开关
	// 影响：单独 WithDeleted 只关掉 tenant 自注入那份谓词，查询仍只剩未删行。
	// 查询面（Query/Row 链）在 DeletedIncluded(ctx) 时把语句置为 Unscoped，
	// 跳过 gorm 原生那份过滤（软删行真正可见）；写面（Update/Delete）仍走
	// scope 本体——WithDeleted 不改变软删语义（硬删/恢复仍须叠加 gorm
	// Unscoped()，与既有文档一致）。WithoutScope 整体跳过租户回调，不经此
	// 分支（软删可见性仍归 gorm 的 Unscoped() 管）。
	queryScope := func(tx *gorm.DB) {
		if st := tx.Statement; st != nil && DeletedIncluded(st.Context) && !ScopeSkipped(st.Context) {
			st.Unscoped = true
		}
		scope(tx)
	}

	setTenant := func(tx *gorm.DB) {
		if ScopeSkipped(tx.Statement.Context) {
			return // 逃生门：不要求 ctx 租户，也不代填（显式写入原样保留）
		}
		sc := tenantScopeSchema(tx)
		if sc == nil {
			failNoTenant(tx)
			return
		}
		f := sc.LookUpField(cfg.column)
		if f == nil {
			return
		}
		ctx := tx.Statement.Context
		tenantID, ok := FromContext(ctx)
		if !ok {
			failNoTenant(tx)
			return
		}
		// #412：Before("gorm:create") 时批量 slice Create(&[]T{...}) 与
		// Model(&T{}).Create(map) 的 ReflectValue 分别是整个 slice / map，
		// 不是单结构体——直接 f.ValueOf 会 reflect panic（GORM 回调无
		// recover，进程直接崩）。按形态分派：显式写入优先逐元素/逐键保留，
		// 零值才从 ctx 回填。
		st := tx.Statement
		switch st.ReflectValue.Kind() {
		case reflect.Struct:
			if v, zero := f.ValueOf(ctx, st.ReflectValue); !explicitTenantValue(v, zero) {
				tx.Statement.SetColumn(cfg.column, tenantID)
			}
		case reflect.Slice, reflect.Array:
			for i := 0; i < st.ReflectValue.Len(); i++ {
				el := st.ReflectValue.Index(i)
				for el.Kind() == reflect.Pointer {
					if el.IsNil() {
						el = reflect.Value{}
						break
					}
					el = el.Elem()
				}
				if !el.IsValid() {
					continue
				}
				switch el.Kind() {
				case reflect.Struct:
					if v, zero := f.ValueOf(ctx, el); explicitTenantValue(v, zero) {
						continue
					}
					if setErr := f.Set(ctx, el, tenantID); setErr != nil {
						if addErr := tx.AddError(setErr); addErr != nil {
							return
						}
					}
				case reflect.Map:
					setMapTenant(tx, el, cfg.column, tenantID)
				}
			}
		case reflect.Map:
			setMapTenant(tx, st.ReflectValue, cfg.column, tenantID)
		default:
			failNoTenant(tx)
		}
		if tx.Error != nil {
			return
		}
		// #448：Create 的 ON CONFLICT 更新面（Save 回退 upsert、显式
		// OnConflict{UpdateAll/DoUpdates}）不过 update 回调的 scope——在这里
		// 补租户谓词（MySQL 方言 fail-closed）。
		guardTenantUpsert(tx, cfg.column, tenantID)
	}

	var removals []func() error
	rollback := func(cause error) error { return rollbackCallbacks(db, removals, cause) }
	nameScope := cfg.callbackPrefix + ":scope"
	nameSet := cfg.callbackPrefix + ":set"

	removals = append(removals, func() error { return db.Callback().Query().Remove(nameScope) })
	if err := db.Callback().Query().Before("gorm:query").Register(nameScope, queryScope); err != nil {
		return rollback(fmt.Errorf("gormx/tenant: 注册 Query 回调失败: %w", err))
	}
	removals = append(removals, func() error { return db.Callback().Update().Remove(nameScope) })
	if err := db.Callback().Update().Before("gorm:update").Register(nameScope, scope); err != nil {
		return rollback(fmt.Errorf("gormx/tenant: 注册 Update 回调失败: %w", err))
	}
	removals = append(removals, func() error { return db.Callback().Delete().Remove(nameScope) })
	if err := db.Callback().Delete().Before("gorm:delete").Register(nameScope, scope); err != nil {
		return rollback(fmt.Errorf("gormx/tenant: 注册 Delete 回调失败: %w", err))
	}
	removals = append(removals, func() error { return db.Callback().Create().Remove(nameSet) })
	if err := db.Callback().Create().Before("gorm:create").Register(nameSet, setTenant); err != nil {
		return rollback(fmt.Errorf("gormx/tenant: 注册 Create 回调失败: %w", err))
	}
	// #411：Row()/Rows() 走独立的 gorm:row 回调链（与 Query 链分开），
	// 必须同步挂 scope，否则同形态的 Model+Where 查询可绕过租户谓词。
	// #421：Row 链 fail-closed 时还要挂上非 nil *sql.Row，否则 gorm 的 Row()
	// 因 Dest 不是 *sql.Row 返回 nil，调用方 .Scan/.Err 即 nil 解引用 panic。
	rowScope := func(tx *gorm.DB) {
		// #467：Raw+Scan（Scan 经 Rows()）/Raw+Row/Rows() 走 Row 回调链，且执行
		// 前不解析 Dest ⇒ Statement.Schema 恒为 nil、此前对合法租户 ctx 也一律
		// ErrNoTenant，与包文档「Raw/Exec 裸 SQL 不经过回调、租户条件须手工拼」
		// 及 Raw+Find 的可用性口径矛盾。Raw 形态（Schema==nil 且 SQL 非空）在
		// ctx 已声明合法租户（或 WithoutScope）时放行、SQL 原样执行；未声明租户
		// 仍 fail-closed；非 Raw 的 Schema 缺失维持 ErrNoTenant。
		if rawRowAllowed(tx) {
			return
		}
		queryScope(tx)
		if errors.Is(tx.Error, ErrNoTenant) && singleRowQuery(tx) {
			failClosedRow(tx)
		}
	}
	removals = append(removals, func() error { return db.Callback().Row().Remove(nameScope) })
	if err := db.Callback().Row().Before("gorm:row").Register(nameScope, rowScope); err != nil {
		return rollback(fmt.Errorf("gormx/tenant: 注册 Row 回调失败: %w", err))
	}
	return nil
}

// explicitTenantValue 报告模型字段值是否已显式写入非空字符串租户（显式写入
// 优先，跨租户搬运等高级场景不被 ctx 覆盖）。
func explicitTenantValue(v any, zero bool) bool {
	if zero {
		return false
	}
	s, ok := v.(string)
	return ok && s != ""
}

// setMapTenant 给 map 形态 Create 回填租户键（#412：Model(&T{}).Create(map)
// 的 ReflectValue 是 map，field.ValueOf 不支持 map）。显式写入的非空字符串
// 优先；键缺失/零值才回填。非字符串键 map 无法判定列名 ⇒ fail-closed。
func setMapTenant(tx *gorm.DB, m reflect.Value, col, tenantID string) {
	if m.Kind() != reflect.Map || m.IsNil() || m.Type().Key().Kind() != reflect.String {
		failNoTenant(tx)
		return
	}
	key := reflect.ValueOf(col).Convert(m.Type().Key())
	if v := m.MapIndex(key); v.IsValid() && explicitTenantValue(v.Interface(), v.IsZero()) {
		return
	}
	if st := tx.Statement; st != nil {
		if _, ok := st.Dest.(map[string]interface{}); ok {
			st.SetColumn(col, tenantID) // 单 map Dest：与 SetColumn 的 map 回填口径一致
			return
		}
	}
	elem := reflect.ValueOf(tenantID)
	if !elem.Type().AssignableTo(m.Type().Elem()) {
		if !elem.Type().ConvertibleTo(m.Type().Elem()) {
			failNoTenant(tx)
			return
		}
		elem = elem.Convert(m.Type().Elem())
	}
	m.SetMapIndex(key, elem)
}
