// join.go —— JOIN 式预加载（Joins/InnerJoins 关联名形态）的租户谓词注入
// （#462）。

package tenant

import (
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// resolveJoinRelations 把 gorm Joins("Parent") / Joins("Mid.Root") 的关联名
// 解析成关联链。任一段在 schema 关联表里解析不到（裸 SQL JOIN、拼错的关联名）
// 返回 nil——裸 SQL 是调用方自己写的 SQL，无法也不应自动改写。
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
// 每段算别名：首段 = 关系名，后续段 = 前段未覆盖别名 + "__" + 关系名（与
// utils.NestedRelationName 同形）；显式 join.Alias 只覆盖最后一段。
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
	preds map[string][]clause.Expression
}

func (f joinOnFilter) Build(builder clause.Builder) {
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

// injectTenantJoinPredicates 给优先级在 gorm:query 之前对 Statement.Joins 里
// 按关联名声明的 JOIN 注入 ON 谓词（#462）：目标关联 schema 带租户列时并入
// tenant_id = ?（软删除列同形态 deleted_at IS NULL），列名带关联表别名限定。
// LEFT JOIN 下谓词进 ON 的语义与 Preload 一致：主行保留、他租户关联为 nil；
// InnerJoins 等价于按关联表过滤。用户显式 Joins("Parent", db.Where(...))
// 的既有 ON 条件整体括组后保留，与租户谓词恒为 AND。
//
// 裸 SQL 形态的 JOIN（Joins("LEFT JOIN parents p ON ...")）解析不到关联名，
// 不改写（调用方自己写的 SQL 不在谓词面内，Register godoc 已写明）。
func injectTenantJoinPredicates(stmt *gorm.Statement, root *schema.Schema, column, tenantID string, softDelete bool) {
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
		preds := map[string][]clause.Expression{}
		for idx, rel := range rels {
			target := rel.FieldSchema
			if target == nil || target.LookUpField(column) == nil {
				continue // 全局基础设施表：无租户列，不受影响
			}
			alias := aliases[idx]
			ps := []clause.Expression{
				clause.Eq{Column: clause.Column{Name: column, Table: alias}, Value: tenantID},
			}
			if softDelete && target.LookUpField("deleted_at") != nil {
				ps = append(ps, clause.Eq{Column: clause.Column{Name: "deleted_at", Table: alias}, Value: nil})
			}
			preds[alias] = ps
		}
		if len(preds) == 0 {
			continue
		}
		exprs := []clause.Expression{joinOnFilter{preds: preds}}
		if j.On != nil && len(j.On.Exprs) > 0 {
			exprs = append(exprs, groupedExpr{inner: clause.Where{Exprs: j.On.Exprs}})
		}
		j.On = &clause.Where{Exprs: exprs}
	}
}
