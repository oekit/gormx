// preload.go —— Preload 关联查询的可见性谓词注入（#466）。
//
// gorm 的 Preload 回调另起独立 Statement 执行关联查询（callbacks.preloadDB
// 用 Session{NewDB: true} + 新鲜 Statement），主语句的 scopes 已消费完、不在
// 关联查询上；db.Scopes(rule.Scope(sub)).Preload(...) 的关联行因此此前完全
// 不受可见性约束（越权外键可经 belongs-to Preload 读出他租户整行）。gorm 的
// Preload 条件接受 func(*gorm.DB) *gorm.DB，这里把可见性 scope 追加进
// Statement.Preloads，由 preload 回调在每条关联查询上套用。

package scoper

import (
	"sort"
	"strings"

	"gorm.io/gorm"
	gclause "gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// injectScopePreloadPredicates 给 Statement.Preloads 里声明的每条预载条件
// 追加可见性 scope（#466/#473）：Scope 在 Execute 期执行，此时调用方的 Preload
// 已写进 Statement.Preloads。条件形态是 func(*gorm.DB) *gorm.DB——gorm 在
// preload() 里对每条关联查询调用它；scope 自身用 Scopes 延迟到该关联查询的
// Execute 期，保证与调用方 Preload 条件（含 OR）以 pred AND (...) 组合而不是
// 被 OR 化。
//
// gorm 的 parsePreloadMap 会把点号嵌套名按 "." 拆树（"A.B" → 顶层 A → 内层
// B），preloadEntryPoint 每层查询取的是 preloads[本层精确名]：点号全名的
// scope 只挂在完整键上，中间段查询的 preloads[A] 为空、conds 为空（#473）。
// 因此这里按同一拆树规则向每个层级前缀（"A"、"A.B"）注入 scope；用户已显式
// Preload("A", cond) 时把 scope 追加进该键既有条件（AND 组合、不覆盖），同一
// 键只注入一次（避免多个嵌套键共享前缀时重复注入）。clause.Associations 的
// 条件由 gorm 原样下发到每个顶层关联，scope 按该查询自己的模型 schema 生成
// 谓词。
func injectScopePreloadPredicates(stmt *gorm.Statement, preload func(db *gorm.DB) *gorm.DB) {
	if stmt == nil || preload == nil || len(stmt.Preloads) == 0 {
		return
	}
	names := make([]string, 0, len(stmt.Preloads))
	for name := range stmt.Preloads {
		names = append(names, name)
	}
	sort.Strings(names)
	injected := make(map[string]bool, len(names))
	appendScope := func(name string) {
		if injected[name] {
			return
		}
		injected[name] = true
		args := stmt.Preloads[name]
		next := make([]interface{}, 0, len(args)+1)
		next = append(next, args...)
		next = append(next, preload)
		stmt.Preloads[name] = next
	}
	for _, name := range names {
		parts := strings.Split(name, ".")
		for i := 1; i < len(parts); i++ {
			appendScope(strings.Join(parts[:i], "."))
		}
		appendScope(name)
	}
}

// preloadScopeSchema 取关联查询自己的模型 schema。gorm 为关联查询克隆的
// Statement 带着主语句的父模型 Schema（且 Table 已由 Table("") 清空）——
// 不能沿用 ensureScopeSchema 的「Schema 非 nil 即用」，必须按该查询自己的
// Model/Dest 重新解析（与 Execute 在 scopes 之后执行的 stmt.Parse(Model)
// 同口径：届时 Schema 同样被覆盖为关联目标模型）。Table 为空时 Parse 会按
// 目标 schema 补齐表名，谓词表限定即以目标表名为准。
func preloadScopeSchema(stmt *gorm.Statement) *schema.Schema {
	if stmt == nil {
		return nil
	}
	model := stmt.Model
	if model == nil {
		model = stmt.Dest
	}
	if model == nil || stmt.DB == nil {
		return nil
	}
	if err := stmt.Parse(model); err != nil {
		return nil
	}
	return stmt.Schema
}

// Scope 之外、挂在 Preload 关联查询上的可见性 scope（#466）。
//
// 关联查询的模型 schema 取自该查询自己的 Model/Dest（preload 以
// tx.Model(&[]Target{}) 构建关联查询）；谓词生成复用 joinPredicates：目标表
// 带同名列 ownerColumn ⇒ owner = uid（配置了内置行且目标也带 builtin 列时
// owner = uid OR builtin = value）；规则不完整或目标不带同名列 ⇒ 恒假 1=0
// fail-closed（关联行全部不可见，绝不无过滤放行）。
func (r *Rule[T]) preloadScope(sub Subject) func(db *gorm.DB) *gorm.DB {
	return func(db *gorm.DB) *gorm.DB {
		if db == nil || db.Statement == nil {
			return db
		}
		stmt := db.Statement
		sc := preloadScopeSchema(stmt)
		var pred gclause.Expression = gclause.Expr{SQL: "1=0"}
		if r.valid() && sc != nil {
			if preds := r.joinPredicates(sc, sc.Table, sub); len(preds) > 0 {
				pred = preds[0]
			}
		}
		return prependScopePredicate(db, pred)
	}
}
