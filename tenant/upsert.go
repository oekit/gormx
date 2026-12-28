package tenant

import (
	"errors"
	"strings"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// ErrUpsertUnsupported MySQL 方言下租户表上带更新的 upsert（#448：Save 的
// 「UPDATE 0 行后回退 Create」、OnConflict{UpdateAll} 或 DoUpdates 非空）无法
// 安全注入租户谓词时返回。MySQL 的 ON DUPLICATE KEY UPDATE 语法不带行级
// WHERE，驱动子句构造器也不渲染 OnConflict.Where——谓词写进去会被静默丢弃，
// 继续执行等同跨租户覆盖既有行。本包在语句构造期 fail-closed 返回本哨兵：
// 调用方应改用 Model(...).Updates(...)（走 update 回调带谓词），或在确需
// 跨租户维护时显式 WithContext(WithoutScope(ctx))。DoNothing 与无冲突的
// Create 不受影响。
var ErrUpsertUnsupported = errors.New("gormx/tenant: MySQL 方言下带更新的 upsert 无法注入租户谓词（改用 Model+Updates 或显式 WithoutScope）")

// guardTenantUpsert 给租户表上带更新的 upsert 补租户谓词（#448）。
//
// Save 是两步（gorm finisher_api.go）：先 UPDATE（过 update 回调的 scope，
// 带租户谓词、命中 0 行），随后回退 Clauses(OnConflict{UpdateAll: true}).Create。
// 显式 OnConflict{UpdateAll: true} / {DoUpdates: ...}.Create 同样走 create
// 回调——ON CONFLICT 的 DO UPDATE 面既不过 update 回调，setTenant 也只回填
// 待插入的值，冲突行（已存在的那一行）不受约束：拿到他租户主键即可整体
// 覆盖，或只改 tenant_id 归属后在本租户上下文读走。
//
// 修法：把 tenant_id = ? 写进 clause.OnConflict 的 Where（gorm 在
// DO UPDATE SET 之后渲染为 `WHERE ...`），冲突行属他租户则条件不成立 ⇒
// 0 行、不改写，与 Model+Updates 的 0 行语义一致；本租户行 upsert 不受影响。
// DoNothing 不改写既有行，不属于更新面，不注入（注入会渲染出
// `DO NOTHING WHERE ...` 的非法 SQL）。MySQL 方言 fail-closed 返回
// ErrUpsertUnsupported（见其 godoc）。
func guardTenantUpsert(tx *gorm.DB, column, tenantID string) {
	if tx == nil || tx.Statement == nil {
		return
	}
	st := tx.Statement
	name := clause.OnConflict{}.Name()
	cl, ok := st.Clauses[name]
	if !ok || cl.Expression == nil {
		return
	}
	var oc clause.OnConflict
	switch v := cl.Expression.(type) {
	case clause.OnConflict:
		oc = v
	case *clause.OnConflict:
		if v == nil {
			return
		}
		oc = *v
	default:
		return
	}
	if !onConflictHasUpdateFace(st, oc) {
		return
	}
	if tx.Dialector != nil && strings.EqualFold(tx.Name(), "mysql") {
		if err := tx.AddError(ErrUpsertUnsupported); err != nil {
			return
		}
		return
	}
	addTenantPredicateToOnConflict(&oc, column, tenantID)
	cl.Expression = oc
	st.Clauses[name] = cl
}

// onConflictHasUpdateFace 报告 ON CONFLICT 子句是否会改写已存在行：DoNothing
// 不改写（gorm 渲染时也只看 DoNothing、忽略 DoUpdates，此时若带 Where 会产出
// 非法 SQL，故最先排除）；显式 DoUpdates 非空即更新面；UpdateAll 由 gorm 在
// ConvertToCreateValues 里按 schema 展开，全部列都不可更新时降级为 DoNothing，
// 这里用同一口径预判（schema 无任何可更新列 ⇒ 视作 DoNothing、不注入）。
func onConflictHasUpdateFace(st *gorm.Statement, oc clause.OnConflict) bool {
	if oc.DoNothing {
		return false
	}
	if len(oc.DoUpdates) > 0 {
		return true
	}
	if !oc.UpdateAll {
		return false
	}
	return st != nil && st.Schema != nil && schemaHasUpdatableField(st.Schema)
}

// schemaHasUpdatableField 复刻 gorm ConvertToCreateValues 展开 UpdateAll 时
// 的列筛选口径（gorm callbacks/create.go）：非主键、非 AutoCreateTime，且
// 无「纯默认值」（HasDefaultValue 但既无 DefaultValueInterface 也不是 NULL
// 默认值的列不参与插入值展开）。存在这样的列 ⇒ DoUpdates 非空、不会降级为
// DoNothing。
func schemaHasUpdatableField(sc *schema.Schema) bool {
	for _, f := range sc.Fields {
		if f.PrimaryKey || f.AutoCreateTime != 0 {
			continue
		}
		if f.HasDefaultValue && f.DefaultValueInterface == nil && !strings.EqualFold(f.DefaultValue, "NULL") {
			continue
		}
		return true
	}
	return false
}

// addTenantPredicateToOnConflict 把租户谓词放到 ON CONFLICT WHERE 首位，既有
// 用户条件整体括组——与 scope 的 #426/#449 括组语义一致：用户自带 Or 条件
// 时不得把租户谓词 OR 化（`note = 'a' OR code = 99` 直接拼在谓词后会被
// 解析成 OR 链而放行他租户行）。
func addTenantPredicateToOnConflict(oc *clause.OnConflict, column, tenantID string) {
	pred := clause.Eq{Column: clause.Column{Name: column}, Value: tenantID}
	if len(oc.Where.Exprs) == 0 {
		oc.Where = clause.Where{Exprs: []clause.Expression{pred}}
		return
	}
	inner := clause.Where{Exprs: append([]clause.Expression(nil), oc.Where.Exprs...)}
	oc.Where = clause.Where{Exprs: []clause.Expression{pred, groupedExpr{inner: inner}}}
}
