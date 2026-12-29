// Package tenant —— 多租户强制谓词注入（#225，与 scoper 互补）。
//
// scoper（#102）是**调用侧逐查询**显式 Scopes(rule.Scope(...)) 的行级可见
// 面；本包是**存储层强制注入**面：经 Register 挂上 GORM 回调后，谓词
// tenant_id = tenant.Lookup(ctx) 进每个 Query/Row/Update/Delete——新查询
// 漏挂从「安全事故」变「不可能」。安全级谓词不能靠每个调用点记得挂。
//
// 机制要点（提出方 argus v8.0.0 生产实证，50+ 仓轮询/多租户任务流水在役）：
//
//   - 表模型带 tenant_id 列 ⇒ 谓词无条件注入；无该列（全局基础设施表）
//     不受影响——零声明接入，存量全局表不用改；
//   - 无租户声明（ctx 未写入且未 WithContext(WithoutScope(...))）⇒ 回调
//     直接以 ErrNoTenant 失败（fail-closed：缺声明拒绝执行，绝不静默落入
//     Default 桶或全可见）；显式租户桶用 NewContext(ctx, Default) /
//     NewContext(ctx, "") 声明；
//   - Schema 缺失（裸 Table(...).Update(map)/Updates(map)/Create(map) 等
//     无模型语句）或显式 Table 与模型 schema 表不一致（如
//     Model(&Global{}).Table("tenant_rows")）同样以 ErrNoTenant fail-closed：
//     无法确认目标表是否有租户列时绝不放行，须显式 WithoutScope 逃生；
//   - 显式逃生门 WithoutScope（跨租户对账/清理，调用方注释写明理由）；
//   - 软删除谓词同事注入：表带 deleted_at 列且 ctx 未 WithDeleted ⇒
//     deleted_at IS NULL；逃生门 WithDeleted 供清理/恢复/取证面——查询面
//     （Query/Row 链）单独 WithDeleted(ctx) 即包含软删行（同时跳过 gorm
//     原生软删过滤，#468）；写面（Update/Delete）只跳过 tenant 自注入那份，
//     gorm 原生软删过滤不受影响（硬删/恢复软删行须 WithDeleted + gorm
//     Unscoped()；仅 Unscoped() 时 tenant 仍注入 deleted_at IS NULL ⇒ 闯及
//     0 行）；
//   - Create 回填：tenant_id 零值时从 ctx 归一值回填，显式写入优先（显式
//     写入同样要求 ctx 有租户，否则须 WithoutScope）；单结构体、批量
//     slice（Create(&[]T{...})）与 map（Model(&T{}).Create(map)）同口径；
//   - Upsert 更新面（#448）：Create 带 ON CONFLICT 更新（Save 的「UPDATE
//     0 行后回退 Create」、OnConflict{UpdateAll} 或 DoUpdates 非空）时，把
//     租户谓词写进 DO UPDATE 的 WHERE——冲突行属他租户则 0 行、不改写
//     （与 Model+Updates 同语义），本租户行 upsert 照常；DoNothing 不改写
//     既有行、不受影响；MySQL 方言（ON DUPLICATE KEY UPDATE 无行级 WHERE）
//     直接以 ErrUpsertUnsupported fail-closed（WithoutScope 放行）；
//   - 注册 fail-loud：回调重名/失败即返回 error——回调缺失 = 租户隔离
//     静默失效，必须拒绝半注册状态启动；注册中途失败会摘除已注册回调并
//     撤销登记，不留半注册状态；
//   - Row() fail-closed 形态（#421）：Row 链以 ErrNoTenant 失败时 Row() 仍
//     返回非 nil *sql.Row——.Scan 返回 sql.ErrNoRows（不 panic、不读任何
//     数据），ErrNoTenant 留在链上 db.Error；Rows() 返回 (nil, ErrNoTenant)；
//   - JOIN 式预加载（#462）：`Joins("Parent")` / `InnerJoins("Parent")`
//     （gorm 关联名形态，含嵌套 `A.B`）的关联表带租户列时，`tenant_id = ?`
//     （及软删除 `deleted_at IS NULL`）并入该 JOIN 的 ON 条件——跨租户外键
//     的子行加载不到他租户父行（LEFT JOIN 下关联为 nil，与 Preload 一致；
//     InnerJoins 等价于按关联表过滤）；关联目标为无租户列的全局表不受
//     影响；裸 SQL 形态 `Joins("LEFT JOIN parents p ON ...")` 是调用方手写
//     的 SQL，关联表不在谓词面内（与 Raw/Exec 同口径，须自行拼租户条件）；
//   - Raw/Exec 裸 SQL 不渲染租户谓词（#467）：裸 SQL 站点的租户条件须手工
//     拼（与 scoper 相同的治理口径声明）。Exec 与 Raw+Find 不经过谓词渲染；
//     Raw+Scan（经 Rows()）与 Raw+Row/Rows() 走 Row 回调链——ctx 已声明合法
//     租户（或 WithoutScope）时放行、SQL 原样执行（与 Raw+Find 同口径）；ctx
//     未声明租户仍以 ErrNoTenant fail-closed；非 Raw 的 Schema 缺失（如
//     Table(...).Where(...).Row()）维持 ErrNoTenant。
//   - 子查询链必须自带租户上下文（#451）：gorm 渲染 *gorm.DB 占位实参
//     （如 Where("id IN (?)", sub)）时用全新 Statement 现场执行内层链，且
//     不回传内层错误——直接从根 db 建的子链（db.Model(&T{}).Select("id")，
//     ctx 无租户）内层 ErrNoTenant 会被吞掉，子查询退化为 IN ()、外层
//     err=nil 返回 0 行（安全侧 fail-closed，但静默无信号）。正确形态：
//     子链经 db.WithContext(ctx) 建（tenant.NewContext / WithoutScope 的
//     ctx），或用 [Subquery] 统一注入（ctx 未声明租户时构造期 panic）。
//
// 生命周期: Experimental
package tenant

import (
	"context"
	"errors"
	"strings"
)

// ErrNoTenant 租户列在场但 ctx 未声明租户（且未 WithoutScope）时，回调以
// 本哨兵失败（fail-closed）。调用方应 WithContext(NewContext(ctx, tenantID))，
// 或对跨租户控制面操作显式 WithContext(WithoutScope(ctx))。
var ErrNoTenant = errors.New("gormx/tenant: context has no tenant (use tenant.NewContext or tenant.WithoutScope)")

// Default 显式缺省租户桶：仅由 NewContext(ctx, Default) / NewContext(ctx, "")
// 显式选择，不再作为「未声明租户」的隐式回落值。ID 显式字符串而非空串——
// 空串在 SQL 谓词与缓存键拼接里语义含混（NULL/”/missing 三态），显式
// "default" 单态可判。
const Default = "default"

// ctxKey 租户 ctx 键（私有类型防跨包键碰撞）。
type ctxKey struct{}

// skipKey 强制跳过租户谓词注入的 ctx 键：控制面跨租户运维操作（全库对账/
// 列举）的显式逃生门。机制而非纪律——普通查询永远不带这个键。
type skipKey struct{}

// includeDeletedKey 软删除可见性 ctx 键（默认查询不可见 deleted_at 非空行）。
type includeDeletedKey struct{}

// Normalize 租户 ID 归一：空/纯空白 → Default；其余去空白原样返回。
// 唯一归一出口——存储谓词、缓存键前缀、审计字段全走它，杜绝三态漂移。
// 注意：归一只作用于显式传入的 id；ctx 未声明租户不会调用本函数回退，
// 而是以 ErrNoTenant fail-closed。
func Normalize(id string) string {
	if t := strings.TrimSpace(id); t != "" {
		return t
	}
	return Default
}

// NewContext 把租户写入 ctx（写入前归一；空串显式落入 Default 桶）。
func NewContext(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, ctxKey{}, Normalize(id))
}

// Lookup 从 ctx 取租户 ID，不做 Default 回落：未写入（或空值）返回
// ("", false)。回调据此 fail-closed 报 ErrNoTenant。
func Lookup(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	v, ok := ctx.Value(ctxKey{}).(string)
	if !ok || v == "" {
		return "", false
	}
	return v, true
}

// FromContext 从 ctx 取租户 ID；未写入返回 ("", false)——不再静默回落
// Default。与 Lookup 同义，保留本名供调用方显式判 ok。
func FromContext(ctx context.Context) (string, bool) {
	return Lookup(ctx)
}

// WithoutScope 标记 ctx 为「跳过租户谓词注入」（逃生门；调用方须在注释里
// 写明跨租户理由并接受审计面）。Register 挂的回调认这个标记。
func WithoutScope(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipKey{}, true)
}

// ScopeSkipped 判定 ctx 是否显式跳过租户谓词。
func ScopeSkipped(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(skipKey{}).(bool)
	return v
}

// WithDeleted 标记 ctx「查询包含软删除行」（逃生门；调用方须在注释写明
// 理由）。软删除谓词注入认这个标记（跳过 tenant 自注入的 deleted_at IS NULL）；
// 查询面（Query/Row 链）同时跳过 gorm 原生软删过滤（#468），因此单独
// WithDeleted(ctx) 的 Find/First/Row 即包含本租户软删行——不必再叠加 gorm
// 的 Unscoped()。
//
// 组合语义（#468）：
//   - WithDeleted(ctx).Find(...)：本租户含软删行（查询面作用域）；
//   - Unscoped().Find(...)（ctx 未 WithDeleted）：tenant 仍注入 deleted_at
//     IS NULL ⇒ 只见未删行；
//   - WithDeleted(ctx).Unscoped().Find(...)：含软删行（既有写法，等价）；
//   - 写面（Update/Delete）不受 WithDeleted 影响：只跳过 tenant 自注入谓词，
//     gorm 原生软删过滤仍在——硬删/恢复软删行须 WithDeleted + gorm Unscoped()。
func WithDeleted(ctx context.Context) context.Context {
	return context.WithValue(ctx, includeDeletedKey{}, true)
}

// DeletedIncluded 判定 ctx 是否显式要求包含软删除行。
func DeletedIncluded(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, _ := ctx.Value(includeDeletedKey{}).(bool)
	return v
}

// Key 以租户为前缀拼复合键（缓存键/文件路径段/副作用资源串共用形态）：
// 返回 "<id>/<rest>" 统一形态，同坐标资源跨租户天然分桶。rest 为空返回 "<id>"。
func Key(id, rest string) string {
	id = Normalize(id)
	if rest == "" {
		return id
	}
	return id + "/" + rest
}
