package gormx

import (
	"fmt"
	"reflect"
	"strings"

	bizerrors "github.com/oekit/pkg/errors"
	"gorm.io/gorm"
	gclause "gorm.io/gorm/clause"
	"gorm.io/gorm/schema"
)

// IntSoftDelete 是整型逻辑删除标记（deleted TINYINT：0=未删 1=已删）。
//
// 与 gorm.DeletedAt（时间戳列）的区别：列类型是整型而非时间戳，
// 零值 0 表示未删 ⇒ 零值实体不会被误判为已删。
//
// # 唯一键共存警示（gormx#346）
//
// IntSoftDelete 将 DELETE 改写为 UPDATE deleted = 1，软删行物理上仍留在表中，
// 会继续占用表上的普通 UNIQUE 索引/约束。若实体同时带有业务唯一键（如 email、
// code、union_id 等），「删除后使用相同唯一值重建」将触发数据库唯一约束冲突
// （MySQL 1062 / PostgreSQL 23505 / SQLite UNIQUE constraint → crud.ErrDuplicateKey），
// 且由于正常查询自动过滤 deleted = 0，调用方往往难以察觉是被已删行挡住。
//
// 各方言正确建模方式：
//
//   - PostgreSQL / SQLite（推荐）：使用部分唯一索引（Partial Unique Index）仅约束未删除行，
//     可直接经 [UniqueAliveIndexSQL] 生成迁移 DDL：
//
//     CREATE UNIQUE INDEX IF NOT EXISTS "idx_users_email_alive" ON "users" ("email") WHERE "deleted" = 0
//
//   - MySQL（不支持 WHERE 部分唯一索引）：
//     1) 推荐（MySQL 5.7+ / 8.0+）：利用 UNIQUE 索引忽略 NULL 的特性，新增虚拟生成列与业务列组成唯一索引：
//
//     ALTER TABLE users
//     ADD COLUMN alive_flag TINYINT GENERATED ALWAYS AS (CASE WHEN deleted = 0 THEN 1 ELSE NULL END) VIRTUAL,
//     ADD UNIQUE INDEX idx_users_email_alive (email, alive_flag);
//
//     2) 备选：改用时间戳/主键混淆式软删（未删存 0、已删写入 Unix 时间戳或主键 ID）配合联合唯一键
//     (biz_key, deleted_at)——注意该方案与 IntSoftDelete 固定写 1 的语义不同，需选用对应软删实现。
//
// 来源：kuboard-go/pkg/db/softdelete.go 的已验证实现上移（matrix 决策 U1）。
type IntSoftDelete int

const (
	// IntSoftDeleteAlive 未删除。
	IntSoftDeleteAlive IntSoftDelete = 0
	// IntSoftDeleteRemoved 已删除。
	IntSoftDeleteRemoved IntSoftDelete = 1
)

// QueryClauses 让所有查询自动带上 `deleted = 0`。
func (d IntSoftDelete) QueryClauses(f *schema.Field) []gclause.Interface {
	return []gclause.Interface{intSoftDeleteQueryClause{Field: f}}
}

// UpdateClauses 让更新操作自动带上 `deleted = 0` 条件。
func (d IntSoftDelete) UpdateClauses(f *schema.Field) []gclause.Interface {
	return []gclause.Interface{intSoftDeleteUpdateClause{Field: f}}
}

// DeleteClauses 把 DELETE 改写成 UPDATE deleted = 1。
func (d IntSoftDelete) DeleteClauses(f *schema.Field) []gclause.Interface {
	return []gclause.Interface{intSoftDeleteDeleteClause{Field: f}}
}

// Scan 实现 sql.Scanner。
func (d *IntSoftDelete) Scan(value any) error {
	switch v := value.(type) {
	case nil:
		*d = IntSoftDeleteAlive
	case int64:
		*d = IntSoftDelete(v)
	case int:
		*d = IntSoftDelete(v)
	case []byte:
		// #231：fail-closed——非法字节此前静默置 Alive（已删行被读成未删），
		// 现在报错让上层连接池/查询路径显式失败。
		acc := int64(0)
		for _, b := range v {
			if b < '0' || b > '9' {
				return bizerrors.Newf("gormx: IntSoftDelete.Scan 非法字节 0x%02x（仅接受十进制数字串）", b)
			}
			acc = acc*10 + int64(b-'0')
		}
		*d = IntSoftDelete(acc)
	default:
		// #231：未知驱动类型 fail-closed（此前静默 Alive——把「读不懂」
		// 当「未删」是数据暴露方向的假阴性）
		return bizerrors.Newf("gormx: IntSoftDelete.Scan 不支持的驱动类型 %T", value)
	}
	return nil
}

// Value 实现 driver.Valuer。
func (d IntSoftDelete) Value() (any, error) { return int(d), nil }

// intSoftDeleteQueryClause 对应 gorm.SoftDeleteQueryClause。
type intSoftDeleteQueryClause struct {
	Field *schema.Field
}

func (c intSoftDeleteQueryClause) Name() string                { return "" }
func (c intSoftDeleteQueryClause) Build(gclause.Builder)       {}
func (c intSoftDeleteQueryClause) MergeClause(*gclause.Clause) {}

func (c intSoftDeleteQueryClause) ModifyStatement(stmt *gorm.Statement) {
	if _, ok := stmt.Clauses["soft_delete_enabled"]; ok || stmt.Statement.Unscoped {
		return
	}
	stmt.AddClause(gclause.Where{Exprs: []gclause.Expression{
		gclause.Eq{Column: gclause.Column{Table: gclause.CurrentTable, Name: c.Field.DBName}, Value: int(IntSoftDeleteAlive)},
	}})
	stmt.Clauses["soft_delete_enabled"] = gclause.Clause{}
}

// intSoftDeleteUpdateClause 对应 gorm.SoftDeleteUpdateClause。
type intSoftDeleteUpdateClause struct {
	Field *schema.Field
}

func (c intSoftDeleteUpdateClause) Name() string                { return "" }
func (c intSoftDeleteUpdateClause) Build(gclause.Builder)       {}
func (c intSoftDeleteUpdateClause) MergeClause(*gclause.Clause) {}

func (c intSoftDeleteUpdateClause) ModifyStatement(stmt *gorm.Statement) {
	if stmt.SQL.Len() == 0 && !stmt.Statement.Unscoped {
		intSoftDeleteQueryClause(c).ModifyStatement(stmt)
	}
}

// intSoftDeleteDeleteClause 对应 gorm.SoftDeleteDeleteClause：把 DELETE 变成 UPDATE。
type intSoftDeleteDeleteClause struct {
	Field *schema.Field
}

func (c intSoftDeleteDeleteClause) Name() string                { return "" }
func (c intSoftDeleteDeleteClause) Build(gclause.Builder)       {}
func (c intSoftDeleteDeleteClause) MergeClause(*gclause.Clause) {}

func (c intSoftDeleteDeleteClause) ModifyStatement(stmt *gorm.Statement) {
	if stmt.SQL.Len() == 0 && !stmt.Statement.Unscoped {
		// 与 gorm.SoftDeleteDeleteClause 一致：此时 Delete 回调还没把主键 WHERE
		// 加进来（那段在 ModifyStatement 之后才跑），主键 WHERE 必须自己补——
		// 否则 `db.Delete(&row{ID: 1})` 这类按主键删的调用会因无 WHERE 报
		// ErrMissingWhereClause（UPDATE 重写仍生效）。
		if stmt.Schema != nil {
			_, queryValues := schema.GetIdentityFieldValuesMap(stmt.Context, stmt.ReflectValue, stmt.Schema.PrimaryFields)
			column, values := schema.ToQueryValues(stmt.Table, stmt.Schema.PrimaryFieldDBNames, queryValues)
			if len(values) > 0 {
				stmt.AddClause(gclause.Where{Exprs: []gclause.Expression{gclause.IN{Column: column, Values: values}}})
			}

			if stmt.ReflectValue.CanAddr() && stmt.Dest != stmt.Model && stmt.Model != nil {
				_, queryValues = schema.GetIdentityFieldValuesMap(stmt.Context, reflect.ValueOf(stmt.Model), stmt.Schema.PrimaryFields)
				column, values = schema.ToQueryValues(stmt.Table, stmt.Schema.PrimaryFieldDBNames, queryValues)
				if len(values) > 0 {
					stmt.AddClause(gclause.Where{Exprs: []gclause.Expression{gclause.IN{Column: column, Values: values}}})
				}
			}
		}

		intSoftDeleteQueryClause(c).ModifyStatement(stmt)

		stmt.AddClause(gclause.Set{{
			Column: gclause.Column{Name: c.Field.DBName},
			Value:  int(IntSoftDeleteRemoved),
		}})
		stmt.SetColumn(c.Field.DBName, int(IntSoftDeleteRemoved), true)

		// 把 DELETE 改写成 UPDATE：加 gclause.Update 并用 Update 回调重建 SQL。
		// （对应 gorm.SoftDeleteDeleteClause 的最后两行，缺了它 DELETE 会真的删行）
		stmt.AddClauseIfNotExists(gclause.Update{})
		stmt.Build(stmt.DB.Callback().Update().Clauses...)
	}
}

// UniqueAliveIndexSQL 生成适用于 [IntSoftDelete] 的「仅约束未删除行」部分唯一索引
// DDL（gormx#346），用于避免软删行（deleted = 1）继续占用业务唯一键导致删后重建
// 撞 crud.ErrDuplicateKey。
//
// 方言支持（对齐 GORM Dialector.Name()）：
//   - "postgres" / "sqlite"：生成标准部分唯一索引 DDL
//     CREATE UNIQUE INDEX IF NOT EXISTS "<indexName>" ON "<tableName>" ("col1", ...) WHERE "<deletedCol>" = 0
//   - "mysql"：显式返回错误——MySQL 不支持带 WHERE 的部分唯一索引，请改用生成列
//     （GENERATED ALWAYS AS ... VIRTUAL）+ 普通唯一索引，或改用时间戳软删联合唯一键
//     （详见 [IntSoftDelete] 文档）。
//
// 参数校验（fail-closed，防 SQL 注入）：
//   - indexName、deletedCol 与 cols 中各列均须为简单 SQL 标识符
//     （^[A-Za-z_][A-Za-z0-9_]*$）；
//   - tableName 支持简单表名（users）或单层 schema 限定名（public.users），
//     每段均须满足上述标识符白名单；
//   - deletedCol 为空串时默认使用 "deleted"；
//   - cols 至少包含 1 列且不得重复（大小写不敏感）。
func UniqueAliveIndexSQL(dialect, indexName, tableName, deletedCol string, cols ...string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(dialect)) {
	case "postgres", "sqlite":
	case "mysql":
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 不支持 mysql 方言（MySQL 不支持带 WHERE 的部分唯一索引；请改用生成列 VIRTUAL/STORED + 普通唯一索引，详见 IntSoftDelete 文档）")
	default:
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 不支持的方言 %q（仅支持 postgres / sqlite）", dialect)
	}

	if !isSimpleSQLIdent(indexName) {
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 非法索引名 %q（须匹配 ^[A-Za-z_][A-Za-z0-9_]*$）", indexName)
	}
	quotedTable, err := quoteQualifiedSQLTable(tableName)
	if err != nil {
		return "", err
	}
	if deletedCol == "" {
		deletedCol = "deleted"
	}
	if !isSimpleSQLIdent(deletedCol) {
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 非法软删列名 %q（须匹配 ^[A-Za-z_][A-Za-z0-9_]*$）", deletedCol)
	}
	if len(cols) == 0 {
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 至少需要指定 1 个唯一索引列")
	}

	quotedCols := make([]string, len(cols))
	seen := make(map[string]struct{}, len(cols))
	for i, col := range cols {
		if !isSimpleSQLIdent(col) {
			return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 非法列名 %q（须匹配 ^[A-Za-z_][A-Za-z0-9_]*$）", col)
		}
		lower := strings.ToLower(col)
		if _, dup := seen[lower]; dup {
			return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 存在重复列名 %q", col)
		}
		seen[lower] = struct{}{}
		quotedCols[i] = `"` + col + `"`
	}

	return fmt.Sprintf(
		`CREATE UNIQUE INDEX IF NOT EXISTS %q ON %s (%s) WHERE %q = %d`,
		indexName,
		quotedTable,
		strings.Join(quotedCols, ", "),
		deletedCol,
		int(IntSoftDeleteAlive),
	), nil
}

// isSimpleSQLIdent 校验 s 是否为纯简单 SQL 标识符（^[A-Za-z_][A-Za-z0-9_]*$），
// 比 internal/sqlident.Match 更严格（禁止 "." 防止把限定名或伪造路径塞入列名/索引名）。
func isSimpleSQLIdent(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		isLetter := (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
		isDigit := b >= '0' && b <= '9'
		if i == 0 {
			if !isLetter {
				return false
			}
			continue
		}
		if !isLetter && !isDigit {
			return false
		}
	}
	return true
}

// quoteQualifiedSQLTable 校验并双引号引用表名（支持 table 或 schema.table 两形态）。
func quoteQualifiedSQLTable(tableName string) (string, error) {
	parts := strings.Split(tableName, ".")
	if len(parts) < 1 || len(parts) > 2 {
		return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 非法表名 %q（仅支持 table 或 schema.table）", tableName)
	}
	for i, p := range parts {
		if !isSimpleSQLIdent(p) {
			return "", fmt.Errorf("gormx: UniqueAliveIndexSQL 非法表名 %q（每段须匹配 ^[A-Za-z_][A-Za-z0-9_]*$）", tableName)
		}
		parts[i] = `"` + p + `"`
	}
	return strings.Join(parts, "."), nil
}
