// join.go —— 关联 JOIN 的可见性谓词注入（#463）与主表限定所需的
// schema 解析。

package scoper

import (
	"strings"

	"gorm.io/gorm"
	gclause "gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// ensureScopeSchema 取当前语句的模型 schema：Scope 在 Execute 期（callbacks
// 的 scopes 阶段）执行，早于 gorm 自身的 stmt.Parse(Model)，因此
// Statement.Schema 可能仍为 nil、Statement.Table 为空。这里按 gorm 同一口径
// 用 Model（缺省回退 Dest）现场解析，供主表表名限定与关联 schema 解析使用。
func ensureScopeSchema(stmt *gorm.Statement) *schema.Schema {
	if stmt == nil {
		return nil
	}
	if stmt.Schema != nil {
		return stmt.Schema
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

// resolveJoinRelations 把 gorm Joins("Parent") / Joins("Mid.Root") 的关联名
// 解析成关联链。任一段解析不到（裸 SQL JOIN、拼错的关联名）返回 nil——
// 裸 SQL 是调用方自己写的 SQL，无法也不应自动改写。
func resolveJoinRelations(root *schema.Schema, name string) []*schema.Relationship {
	if root == nil || name == "" {
		return nil
	}
	parts := strings.Split(name, ".")
	rels := make([]*schema.Relationship, 0, len(parts))
	current := root.Relationships.Relations
	for _, part := range parts {
		rel, ok := current[part]
		if !ok || rel == nil || rel.FieldSchema == nil {
			return nil
		}
		rels = append(rels, rel)
		current = rel.FieldSchema.Relationships.Relations
	}
	return rels
}

// joinRelationAliases 按 gorm callbacks.genJoinClause 的同一规则给关联链上
// 每段算别名：首段 = 关系名，后续段 = 前段别名 + "__" + 关系名；显式
// join.Alias 只覆盖最后一段。
func joinRelationAliases(rels []*schema.Relationship, joinAlias string) []string {
	aliases := make([]string, len(rels))
	for i, rel := range rels {
		if i == 0 {
			aliases[i] = rel.Name
		} else {
			aliases[i] = aliases[i-1] + "__" + rel.Name
		}
	}
	if joinAlias != "" && len(aliases) > 0 {
		aliases[len(aliases)-1] = joinAlias
	}
	return aliases
}

// joinOnFilter 是挂到关联 JOIN ON 上的按别名索引谓词集合：gorm 生成每个
// 关联 JOIN 时以 onStmt.Table = 该 JOIN 的表别名 构建 join.On（嵌套 A.B
// 的逐段 JOIN 共用同一 join.On），本表达式按当前别名取用对应谓词。无谓词
// 的别名渲染为 1=1（不改变该段语义）。
type joinOnFilter struct {
	preds map[string][]gclause.Expression
}

func (f joinOnFilter) Build(builder gclause.Builder) {
	alias := ""
	if st, ok := builder.(*gorm.Statement); ok {
		alias = st.Table
	}
	preds := f.preds[alias]
	if len(preds) == 0 {
		if _, err := builder.WriteString("1=1"); err != nil {
			return
		}
		return
	}
	for i, p := range preds {
		if i > 0 {
			if _, err := builder.WriteString(" AND "); err != nil {
				return
			}
		}
		p.Build(builder)
	}
}

// injectScopeJoinPredicates 在 Execute 期给 Statement.Joins 里按关联名声明的
// JOIN 注入可见性谓词（#463）：gorm 生成关联 JOIN 的 ON 只有外键等值，关联
// 行此前完全不受可见性约束。predsFor 按关联目标 schema 与 gorm 给该段的
// 表别名为每段生成谓词；LEFT JOIN 下谓词进 ON 的语义 = 主行保留、不可见
// 关联为 nil，InnerJoins 等价于按关联表过滤。用户显式 Joins("X", db.Scopes(...))
// 的既有 ON 条件整体括组后保留，与可见性谓词恒为 AND。裸 SQL 形态的 JOIN
// 解析不到关联名，不改写（Scope godoc 已写明）。
func injectScopeJoinPredicates(stmt *gorm.Statement, root *schema.Schema, predsFor func(target *schema.Schema, alias string) []gclause.Expression) {
	if stmt == nil || root == nil || len(stmt.Joins) == 0 {
		return
	}
	for i := range stmt.Joins {
		j := &stmt.Joins[i]
		if j.Expression != nil {
			// genJoinClause 对 Expression 形态只原样渲染，无 ON 可挂。
			continue
		}
		rels := resolveJoinRelations(root, j.Name)
		if len(rels) == 0 {
			continue
		}
		aliases := joinRelationAliases(rels, j.Alias)
		preds := map[string][]gclause.Expression{}
		for idx, rel := range rels {
			if ps := predsFor(rel.FieldSchema, aliases[idx]); len(ps) > 0 {
				preds[aliases[idx]] = ps
			}
		}
		if len(preds) == 0 {
			continue
		}
		exprs := []gclause.Expression{joinOnFilter{preds: preds}}
		if j.On != nil && len(j.On.Exprs) > 0 {
			exprs = append(exprs, groupedWhereExpr{inner: gclause.Where{Exprs: j.On.Exprs}})
		}
		j.On = &gclause.Where{Exprs: exprs}
	}
}
