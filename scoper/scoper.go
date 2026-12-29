// Package scoper 提供行级数据可见性规则的单源插件（#102）：同一份规则定义
// 同时驱动 SQL WHERE 面（GORM scope）与内存判定面（CheckScope 形态），
// 消除「SQL 侧手搓 WHERE 变体 + 服务层 if 同规则两处维护」的双轨漂移面
// ——规则改动要两处同步、SQL 侧列名字符串拼接无类型保护、拼错编译期不可发现。
//
// 规则形态覆盖消费方实证的「admin 全量 / 其余仅本人 + 内置行可见」矩阵：
//
//	rule := scoper.NewRule[Task]("uid", func(t Task) int64 { return t.UID },
//	    scoper.WithBuiltinRows("is_builtin", true, func(t Task) bool { return t.Builtin }))
//
//	// SQL 面：与既有仓储形态共存——Scope 把可见性谓词放 WHERE 首位、并把
//	// 既有用户条件（含 .Or(...)）整体括成一个括号组以 AND 组合（#449），
//	// 与用户侧 Where/Or 以任意顺序组合都不会把谓词 OR 化
//	db.Scopes(rule.Scope(scoper.Subject{UID: uid, Admin: isAdmin})).Find(&items)
//
//	// 内存面：同一份规则求值（服务层 CheckScope 的单源替身）
//	if !rule.Allows(item, scoper.Subject{UID: uid, Admin: isAdmin}) { ... }
//
// # 关联加载与表限定（#463、#466）
//
// 谓词列名带当前语句表限定（JOIN 同带 owner 列的表不再 ambiguous column）；
// Joins/InnerJoins 按关联名声明的 JOIN（含嵌套 A.B）逐段并入可见性谓词到
// ON：目标表带同名列 ownerColumn 时按同款规则过滤（含内置行分支），不带
// 同名列时关联行 fail-closed 不可见（LEFT JOIN 关联为 nil、InnerJoins 整行
// 过滤）；裸 SQL 形态的 JOIN 是调用方手写 SQL，不在可见性面内。
//
// Preload 关联查询同受可见性约束（#466）：gorm 的 Preload 回调另起独立
// Statement 执行关联查询、不继承主语句的 scopes——Scope 把同一套可见性
// scope 追加进 Statement.Preloads 的预载条件，关联查询（含嵌套 A.B 与
// Associations）按自己的模型 schema 走 joinPredicates 同款规则（owner 列 /
// 内置行分支；目标表不带同名列或规则缺失 ⇒ 1=0 fail-closed）。与调用方
// Preload 条件（含 OR）以 pred AND (...) 组合。
//
// # 与两轨现状的关系
//
// 消费方此前的三变体（ApplyScope / ApplyScopeOrBuiltin / ApplyScopeWithSystem）
// 在这里是同一 Rule 的两种配置：不配 WithBuiltinRows = 仅本人；配上 = 本人
// OR 内置行。admin 旁路在 Subject 上显式声明（role→admin 的解释属调用方）。
//
// # fail-closed 契约
//
// 规则未配置完整（ownerColumn 空 / ownerOf nil；配置了 WithBuiltinRows 时
// column 空 / match nil，#195）时：SQL 面注入恒假 1=0、内存面恒 false——
// 可见性规则缺失时宁可全不可见，绝不无过滤放行（与 crud 包 Query 的
// fail-closed 同一纪律）。
// 生命周期: Experimental
package scoper

import (
	"gorm.io/gorm"
	gclause "gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// Subject 是一次可见性判定的主体。
type Subject struct {
	// UID 行所有者标识（与 Rule 的 OwnerColumn 同域）。
	UID int64
	// Admin 管理员旁路：true 时全量可见（SQL 面恒等 scope / 内存面恒 true）。
	Admin bool
}

// Rule[T] 是行级可见性规则的单源定义：admin 全量 / 其余仅本人，
// 可选内置行（如系统预置数据）对所有人可见。不可变，构造后可并发共享。
type Rule[T any] struct {
	ownerColumn string
	ownerOf     func(T) int64
	builtin     *builtinRule[T]
}

// builtinRule 是内置行可见性声明的两面：column/value 驱动 SQL 面
// （WHERE <column> = <value>），match 驱动内存面。两面在同一个配置点
// 相邻声明（这正是「单源」要消灭的双轨漂移面的收口处）——match 必须与
// column=value 同义，Rule 的测试矩阵（TestRule_Matrix 两面一致性）固化
// 这一契约的验证形态。
type builtinRule[T any] struct {
	column string
	value  any
	match  func(T) bool
}

// RuleOption 配置 Rule 的行为（函数选项模式；不裸用 Option 之名，
// 避免多包 co-import 冲突）。
type RuleOption[T any] func(*Rule[T])

// NewRule 创建行级可见性规则。ownerColumn 是行所有者的**数据库列名**
// （SQL WHERE 侧直接使用，禁止拼入用户输入）；ownerOf 从实体取所有者标识
// （内存面），两者必须指向同一语义列。
func NewRule[T any](ownerColumn string, ownerOf func(T) int64, opts ...RuleOption[T]) *Rule[T] {
	r := &Rule[T]{ownerColumn: ownerColumn, ownerOf: ownerOf}
	for _, opt := range opts {
		if opt != nil {
			opt(r)
		}
	}
	return r
}

// WithBuiltinRows 声明内置行可见：非 admin 主体除本人行外还可见
// `<column> = <value>` 的行（SQL 面 owner = ? OR column = value；
// 内存面 ownerOf(row) == uid 或 match(row)）。column 禁止拼入用户输入。
//
// column 为空或 match 为 nil 属非法配置：规则**整体**走 fail-closed
// （SQL 面恒假 1=0、内存面恒 false，#195）——此前不在完整性判定里，
// match nil 在 Allows 内存面 nil func call 直接 panic、column 空在 Scope
// SQL 面拼出非法 SQL（500），都不是声明的 fail-closed 形态。
func WithBuiltinRows[T any](column string, value any, match func(T) bool) RuleOption[T] {
	return func(r *Rule[T]) {
		r.builtin = &builtinRule[T]{column: column, value: value, match: match}
	}
}

// valid 报告规则是否配置完整（fail-closed 判定用）：owner 侧与 builtin 侧
// 任一缺失即不完整（#195——builtin 误配此前不在判定里，两面表现分别为
// 内存面 panic 与 SQL 面 500，与包文档声明的「恒假 1=0 / 恒 false」不符）。
func (r *Rule[T]) valid() bool {
	if r == nil || r.ownerColumn == "" || r.ownerOf == nil {
		return false
	}
	if r.builtin != nil && (r.builtin.column == "" || r.builtin.match == nil) {
		return false
	}
	return true
}

// Scope 返回 SQL 面的 GORM scope 函数：
//
//   - Admin：恒等 scope（全量，不过滤）；
//   - 规则缺失或语句表名不可判定：注入恒假 1=0（fail-closed，绝不无过滤放行）；
//   - 其余：WHERE owner = uid（配置了内置行时为 owner = uid OR col = val）。
//
// 谓词列名带表限定（#463）：owner / builtin 列用当前语句表名限定（如
// `scoped_tasks`.`uid` = ?）——裸列名在主查询 JOIN 另一张同带 owner 列的
// 表时撞名，SQL 直接报 ambiguous column name。语句表名取自 gorm 解析后的
// Statement.Table（Scope 执行早于 gorm 自身的模型解析，这里按 Model/Dest
// 现场解析）；表名不可判定时按 fail-closed 注入 1=0。
//
// 关联 JOIN 同受可见性约束（#463）：Joins/InnerJoins 按关联名声明的 JOIN
// （含嵌套 A.B）逐段解析关联 schema——目标表带同名列 ownerColumn 时把
// 同款谓词（含内置行分支）以关联表别名限定并入该 JOIN 的 ON；目标表不带
// 同名列（或规则缺失）时关联行按 fail-closed 不可见（ON 加 1=0）：LEFT
// JOIN 下关联为 nil，InnerJoins 等价于按关联表过滤。裸 SQL 形态的 JOIN
// （Joins("LEFT JOIN assets a ON ...")）是调用方手写 SQL，不在可见性面内。
//
// Preload 关联查询（#466）同受可见性约束：挂在同一链上的 Preload(...) 关联
// 查询带同款谓词（目标表带同名列 ownerColumn ⇒ owner = uid，配置内置行且
// 目标也带 builtin 列时 owner = uid OR builtin = value；目标不带同名列或
// 规则缺失 ⇒ 1=0 fail-closed），调用方 Preload 条件（含 OR）与谓词以 AND
// 组合。Preload 须在 Scope 执行前挂到链上（db.Scopes(...).Preload(...)
// 任一顺序均可；直接 rule.Scope(sub)(db) 后不能再追加 Preload）。
//
// 谓词位置纪律（#449）：Scope 既可直接调用，也可以经 db.Scopes 延迟挂接
// （Execute 期才执行，届时调用方的 Where/Or 已在 WHERE 表达式列表里）。
// 无论哪种挂接方式，谓词都放 WHERE 首位，且既有用户条件整体括成一个括号组
// 以 AND 组合——恒为 pred AND (user-conditions)。此前直接 db.Where 追加
// 在尾部会被用户 .Or(...) / 既有 OR 表达式 OR 化（只保护最后一个 OR 臂、
// 或把 fail-closed 的 1=0 短路），行级可见性静默失效。
//
// 返回的 scope 无共享可变状态，可复用、可并发。
func (r *Rule[T]) Scope(sub Subject) func(db *gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		if sub.Admin {
			return db
		}
		if db == nil || db.Statement == nil {
			return db
		}
		stmt := db.Statement
		sc := ensureScopeSchema(stmt)
		table := stmt.Table
		var pred gclause.Expression
		switch {
		case !r.valid() || table == "":
			pred = gclause.Expr{SQL: "1=0"}
		case r.builtin != nil:
			pred = gclause.Or(
				gclause.Eq{Column: gclause.Column{Name: r.ownerColumn, Table: table}, Value: sub.UID},
				gclause.Eq{Column: gclause.Column{Name: r.builtin.column, Table: table}, Value: r.builtin.value},
			)
		default:
			pred = gclause.Eq{Column: gclause.Column{Name: r.ownerColumn, Table: table}, Value: sub.UID}
		}
		db = prependScopePredicate(db, pred)
		injectScopeJoinPredicates(stmt, sc, func(target *schema.Schema, alias string) []gclause.Expression {
			return r.joinPredicates(target, alias, sub)
		})
		injectScopePreloadPredicates(stmt, r.preloadScope(sub))
		return db
	}
}

// joinPredicates 生成单个关联 JOIN 的可见性谓词（#463）：
//
//   - 规则不完整或关联目标 schema 不带同名列 ownerColumn：1=0 fail-closed
//     （无法判定关联行归属时宁可全不可见，与包级 fail-closed 契约同口径；
//     此前关联行完全不受约束，主体持有指向他人行的外键即可经 Joins 读到）；
//   - 目标带 ownerColumn：<别名>.ownerColumn = uid；配置了内置行且目标也带
//     builtin 列时同主表形态为 (owner = uid OR builtin = value)。
func (r *Rule[T]) joinPredicates(target *schema.Schema, alias string, sub Subject) []gclause.Expression {
	if !r.valid() || target == nil || target.LookUpField(r.ownerColumn) == nil {
		return []gclause.Expression{gclause.Expr{SQL: "1=0"}}
	}
	owner := gclause.Eq{Column: gclause.Column{Name: r.ownerColumn, Table: alias}, Value: sub.UID}
	if r.builtin != nil && target.LookUpField(r.builtin.column) != nil {
		return []gclause.Expression{gclause.Or(owner,
			gclause.Eq{Column: gclause.Column{Name: r.builtin.column, Table: alias}, Value: r.builtin.value})}
	}
	return []gclause.Expression{owner}
}

// groupedWhereExpr 把既有 WHERE 表达式整体括成 (...)：内部按
// clause.Where.Build 的同一语义渲染（保留 AND/OR 优先级与首条 Or 换位规则）。
// 与 tenant 包 #426 的 groupedExpr 同形。
type groupedWhereExpr struct {
	inner gclause.Expression
}

func (g groupedWhereExpr) Build(builder gclause.Builder) {
	// builder.WriteByte 的 error 返回在 clause.Builder 上仅为接口签名（实际不会
	// 失败）；仍显式判错以满足 errcheck。
	if err := builder.WriteByte('('); err != nil {
		return
	}
	g.inner.Build(builder)
	if err := builder.WriteByte(')'); err != nil {
		return
	}
}

// prependScopePredicate 把可见性谓词放 WHERE 最前，并把既有用户条件整体包成
// 一个括号组（#449，与 tenant/register.go #426 的 prependScopedPredicates 同
// 构）：恒为 pred AND (user-conditions)。
//
// 直接追加在尾部（旧实现）会被 gorm clause.Where 的 buildExprs 按首条
// OrConditions 换位/平铺拼接，导致 a OR b AND uid=5（只保护最后一个 OR 臂）
// 甚至 uid=5 OR a（谓词并入 OR 链）、mine OR shared AND 1=0（fail-closed
// 被 Or 短路）。括组把用户条件（含 Or、含 1=0 所在组）整体变成一个 AND 项。
func prependScopePredicate(db *gorm.DB, pred gclause.Expression) *gorm.DB {
	if db == nil || db.Statement == nil {
		return db
	}
	stmt := db.Statement
	exprs := []gclause.Expression{pred}
	name := gclause.Where{}.Name()
	if cl, ok := stmt.Clauses[name]; ok {
		if existing := cl.Expression; existing != nil {
			if w, isWhere := existing.(gclause.Where); isWhere {
				if len(w.Exprs) > 0 {
					exprs = append(exprs, groupedWhereExpr{inner: w})
				}
			} else {
				exprs = append(exprs, groupedWhereExpr{inner: existing})
			}
		}
		cl.Expression = gclause.Where{Exprs: exprs}
		stmt.Clauses[name] = cl
		return db
	}
	stmt.AddClause(gclause.Where{Exprs: exprs})
	return db
}

// Allows 是内存面判定：与 Scope 完全同一规则求值。
//
//	Admin ⇒ true；ownerOf(row) == sub.UID ⇒ true；
//	配置了内置行且 match(row) ⇒ true；其余 false。
//
// 规则缺失时恒 false（fail-closed，与 Scope 的 1=0 对偶）。
func (r *Rule[T]) Allows(row T, sub Subject) bool {
	if sub.Admin {
		return true
	}
	if !r.valid() {
		return false
	}
	if r.ownerOf(row) == sub.UID {
		return true
	}
	return r.builtin != nil && r.builtin.match(row)
}
