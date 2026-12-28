// Package gormrepo 提供 github.com/oekit/gormx/crud 仓储接口的 GORM 实现。
//
// crud 包保持 ORM 无关（接口 + 中性 Query 构建器），本包把
// QuerySpec 翻译为 gorm.DB 语句——import crud 不再传递编译依赖 GORM。
//
//	import (
//		"github.com/oekit/gormx/crud"
//		gormrepo "github.com/oekit/gormx/gormrepo"
//	)
//
//	repo := gormrepo.NewGormRepository[Project, int64](db)
//	svc := crud.NewBaseService[Project, int64, CreateReq, UpdateReq](repo)
//
// 多租户/行级隔离可挂查询装饰器（scope 自动注入，含按 ID 路径；例中
// identity.UID(ctx) 是读者自己的租户身份提取函数占位，非本包 API）：
//
//	repo := gormrepo.NewGormRepository[Project, int64](db,
//	    gormrepo.WithQueryDecorator[Project](func(ctx context.Context) func(*gorm.DB) *gorm.DB {
//	        uid := identity.UID(ctx)
//	        return func(db *gorm.DB) *gorm.DB { return db.Where("uid = ?", uid) }
//	    }),
//	    gormrepo.WithScopeRequired[Project](), // fail-closed
//	)
//
// 生命周期: Stable
package gormrepo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/crud"
	bizerrors "github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/pagination"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// ErrNotFound 透传 crud.ErrNotFound（哨兵定义在根包，Service 层依赖它判 404）。
var ErrNotFound = crud.ErrNotFound

// GormRepository 是基于 GORM 的仓储实现。
// ID 为实体主键类型（int64 自增 / string 文本主键等，见 crud.Repository）。
// 查询装饰器（WithQueryDecorator）配置在实例上，RunInTx / WithTx 产出的
// 副本继承同一配置——「事务 + 行锁读」路径同样自动注入 scope。
type GormRepository[T any, ID comparable] struct {
	db  *gorm.DB
	cfg gormRepoConfig[T]
}

// NewGormRepository 创建 GORM 仓储实例。
// opts 省略时为纯 passthrough（单租户零负担）；多租户见 WithQueryDecorator /
// WithScopeRequired。
//
// nil db 属构造期编程错误，直接 panic fail-loud（gormx#427，与同包
// RunWithAdvisoryLock / RepairSequences / SavePatch / tenant.Register 的
// nil 依赖 fail-fast 口径一致）：此前构造「成功」、首个数据依赖调用才 nil
// 指针 panic，故障点与根因点距离最远。
func NewGormRepository[T any, ID comparable](db *gorm.DB, opts ...RepositoryOption[T]) *GormRepository[T, ID] {
	if db == nil {
		panic("gormrepo: NewGormRepository requires a non-nil *gorm.DB (db is nil; gormx#427)")
	}
	cfg := gormRepoConfig[T]{}
	for _, o := range opts {
		o(&cfg)
	}
	return &GormRepository[T, ID]{db: db, cfg: cfg}
}

// Create 创建记录。
// 不套查询装饰器（插入路径的身份注入属于 model hook，见 GORM BeforeCreate）。
// 唯一键冲突统一映射为 crud.ErrDuplicateKey 哨兵（gormx#181，见 wrapUniqueViolation）。
func (r *GormRepository[T, ID]) Create(ctx context.Context, entity *T) error {
	return wrapUniqueViolation(r.db.WithContext(ctx).Create(entity).Error)
}

// BatchCreate 批量创建记录。同 Create 不套查询装饰器。
// 唯一键冲突统一映射为 crud.ErrDuplicateKey 哨兵（gormx#181）。
//
// 原子性契约（gormx#345）：显式以 Transaction 包裹整次 CreateInBatches，
// 即使底层 *gorm.DB 配置了 SkipDefaultTransaction: true，跨多批次插入中途失败
// 也会整批回滚，不会出现前序批次已独立提交的部分落库边界（进而避免上层缓存/
// 布隆过滤器装饰器漏补录导致已落库行恒 ErrNotFound）。
// 空切片直接返回 nil，不开启空事务。
func (r *GormRepository[T, ID]) BatchCreate(ctx context.Context, entities []*T, batchSize int) error {
	if len(entities) == 0 {
		return nil
	}
	if batchSize <= 0 {
		batchSize = 100
	}
	err := r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return tx.CreateInBatches(entities, batchSize).Error
	})
	return wrapUniqueViolation(err)
}

// wrapUniqueViolation 把唯一键冲突的驱动原始错误统一映射到
// [crud.ErrDuplicateKey] 哨兵（gormx#181）：判据单源 gormx.IsUniqueViolation
// （gorm.ErrDuplicatedKey / mysql 1062 / pg SQLSTATE 23505 / sqlite UNIQUE
// constraint），驱动文案匹配收敛回本包单点——消费方在 WithErrMapper / 出口
// 分型一律 errors.Is(err, crud.ErrDuplicateKey)，不再各自子串匹配。双 %w
// 包装（Go 1.20 multi-error wrap）让哨兵与原始驱动错误同链：errors.Is 命中
// 哨兵，errors.As 仍可取到原始驱动错误的类型化字段（如 pgconn.PgError 的
// 码位/约束名），文案与码位不丢。
func wrapUniqueViolation(err error) error {
	if err == nil {
		return nil
	}
	if gormx.IsUniqueViolation(err) {
		return fmt.Errorf("%w: %w", crud.ErrDuplicateKey, err)
	}
	return err
}

// RunInTx 在事务中执行 fn（TxRepository 能力）。
// fn 收到的事务仓储继承本实例的查询装饰器配置——scope 在 tx 之上应用，
// 「事务 + 行锁读」路径不会丢 scope。
func (r *GormRepository[T, ID]) RunInTx(ctx context.Context, fn func(repo crud.Repository[T, ID]) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		return fn(r.WithTx(tx))
	})
}

// GetByIDForUpdate 按 ID 行锁读取（TxRepository 能力）。
// sqlite 方言跳过 FOR UPDATE 子句：dialector 不支持该语法会直接报
// 语法错误，且 sqlite 单写者模型下事务天然串行，锁无增量价值。
// 经 GetOne 走查询装饰器（行锁读同样自动注入 scope）。
// 主键条件经 GORM schema 解析主键列名（不要求主键列名为 "id"，与
// GetByID/UpdateFields/Delete 同一承诺，#194）：列名按当前方言引用后走
// WhereRaw 占位符参数化（Where 对保留字列名建议的同一路径），文本主键值
// 同样不会被误解析为 SQL 片段。此前硬编码 Where("id", ...)——主键列名非
// id 的实体在此直接 no such column，且它是 BaseService.Update 事务路径
// （crud/service.go 行锁读）的唯一入口，上层调用方无法绕过。
func (r *GormRepository[T, ID]) GetByIDForUpdate(ctx context.Context, id ID) (*T, error) {
	pk, err := r.primaryKeyColumn()
	if err != nil {
		return nil, err
	}
	var quote bytes.Buffer
	r.db.QuoteTo(&quote, pk)
	q := crud.NewQuery().WhereRaw(quote.String()+" = ?", id)
	if r.db.Name() != "sqlite" {
		q = q.ForUpdate()
	}
	return r.GetOne(ctx, q)
}

// primaryKeyColumn 解析模型主键列名（单源 gormx.PrimaryKeyColumn，gormx#247）：
// clause.PrimaryColumn 由 GORM 在语句构建期解析，中性 Query 拿不到该结果，
// 此处显式解析（GORM 内部按 DB 缓存 schema，重复 Parse 是缓存命中）。
func (r *GormRepository[T, ID]) primaryKeyColumn() (string, error) {
	var model T
	return gormx.PrimaryKeyColumn(r.db, model)
}

// GetByID 根据 ID 获取记录。
// 主键条件经 clause.PrimaryColumn 由 schema 解析（不要求主键列名为 "id"，
// 文本主键值不会被误解析为 SQL 片段——GORM 对内联 string 参数按条件
// 语句处理，非数字即注入面，故按 ID 路径一律走 clause 而非内联值）。
// 自动注入查询装饰器（按主键路径最常见的越权缺口，必须过 scope）。
func (r *GormRepository[T, ID]) GetByID(ctx context.Context, id ID) (*T, error) {
	db, err := r.scopedDB(ctx)
	if err != nil {
		return nil, err
	}
	var entity T
	if err := db.Where(clause.Eq{Column: clause.PrimaryColumn, Value: id}).First(&entity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, fmt.Errorf("%w: id=%v", crud.ErrNotFound, id)
		}
		return nil, err
	}
	return &entity, nil
}

// GetOne 根据查询条件获取单条记录。
func (r *GormRepository[T, ID]) GetOne(ctx context.Context, q *crud.Query) (*T, error) {
	db, scope, err := r.scopedDBWithScope(ctx)
	if err != nil {
		return nil, err
	}
	if q != nil {
		db = applyQueryWithScope(db, q, scope)
	}
	var entity T
	if err := db.First(&entity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, crud.ErrNotFound
		}
		return nil, err
	}
	return &entity, nil
}

// GetByCondition 根据原始 where 条件获取单条记录。
func (r *GormRepository[T, ID]) GetByCondition(ctx context.Context, query any, args ...any) (*T, error) {
	db, err := r.scopedDB(ctx)
	if err != nil {
		return nil, err
	}
	var entity T
	if err := db.Where(query, args...).First(&entity).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, crud.ErrNotFound
		}
		return nil, err
	}
	return &entity, nil
}

// List 查询列表并返回分页结果。
// total 在不带分页的条件下统计，分页仅作用于列表查询。
// 带 GroupBy 时 total 为分组数（对分组结果做子查询计数，与 Count/PaginateList
// 同口径）——直接 COUNT(*) 会按组聚合、GORM 只读第一行，total 退化为第一组
// 的行数。
// 计数与列表语句均注入查询装饰器。
func (r *GormRepository[T, ID]) List(ctx context.Context, q *crud.Query) ([]T, int64, error) {
	var total int64
	// Count 必须在不带 OFFSET/LIMIT 的语句上执行：
	// OFFSET 会跳过聚合行，page>=2 时 total 恒为 0
	if q != nil && q.Spec().GroupBy != "" {
		var err error
		total, err = r.countGrouped(ctx, q)
		if err != nil {
			return nil, 0, err
		}
	} else {
		countDB, countScope, err := r.scopedDBWithScope(ctx)
		if err != nil {
			return nil, 0, err
		}
		if q != nil {
			countDB = countStatement(countDB, q, false, countScope)
		}
		if err := countDB.Model(new(T)).Count(&total).Error; err != nil {
			return nil, 0, err
		}
	}

	listDB, listScope, err := r.scopedDBWithScope(ctx)
	if err != nil {
		return nil, 0, err
	}
	if q != nil {
		// 绑定模型供 applySpec 解析主键、注入分页 tiebreaker（#269）：
		// 未显式排序的分页查询此前在页边界无全序保证（跨页重复/丢失）。
		// #450：Preload 关联查询同套 listScope（applyQueryWithScope）。
		listDB = listDB.Model(new(T))
		listDB = applyQueryWithScope(listDB, q, listScope)
	}
	var list []T
	if err := listDB.Find(&list).Error; err != nil {
		return nil, 0, err
	}

	return list, total, nil
}

// Update 更新记录，回传受影响行数（0 = 未命中任何行 / MySQL 同值 no-op）。
// opts 限定写入列（crud.UpdateOption{Columns: ...}）：非空时只写白名单列
// （immutable 列保护，零值列显式写入），空时全字段覆写。
// 自动注入查询装饰器（按主键路径：漏 scope = 越权改他行）。
//
// 不用 gorm.Save：Save 在 UPDATE 命中 0 行时回退 upsert
// （INSERT ... ON CONFLICT DO UPDATE），完全绕过 scope WHERE，多租户下
// 等同越权写旁路。改用 Select + Updates 更新，scope WHERE
// 与主键条件合并且无 upsert 旁路（0 行即结束，不插入）。
func (r *GormRepository[T, ID]) Update(ctx context.Context, entity *T, opts ...crud.UpdateOption) (int64, error) {
	// gormx#198：主键为零值的实体 + 查询装饰器时，GORM 的
	// ErrMissingWhereClause 安全网被装饰器注入的 WHERE 顶替——单行更新
	// 静默放大为 scope 内全表 UPDATE（err==nil、RowsAffected=N，无告警；
	// 无装饰器时 GORM 显式报错，两种配置行为相反）。入口先按 schema 语义
	// 校验主键非零（指针/自定义 Valuer 的零值判定走 field.ValueOf），把
	// 「静默全表写」变成显式错误，与同文件其余按 ID 路径的显式主键条件
	// 纪律统一。
	rv := reflect.Indirect(reflect.ValueOf(entity))
	if !rv.IsValid() {
		return 0, bizerrors.New("gormx: Update requires a non-nil entity")
	}
	// 主键字段解析单源 gormx.PrimaryKeyField（gormx#247）：零值判定需要
	// 字段本体（指针/自定义 Valuer 的零值语义走 field.ValueOf），列名判空
	// 不足以覆盖。
	field, err := gormx.PrimaryKeyField(r.db, entity)
	if err != nil {
		return 0, err
	}
	if _, isZero := field.ValueOf(ctx, rv); isZero {
		return 0, bizerrors.Newf("gormx: Update requires non-zero primary key on entity %T（零主键 + 查询装饰器会把单行更新静默放大为 scope 内全表 UPDATE，gormx#198）", entity)
	}
	db, err := r.scopedDB(ctx)
	if err != nil {
		return 0, err
	}
	// 缺省全字段覆写（Select("*")：零值列也显式写入，不受 struct 零值跳过摆布）；
	// 白名单非空时只写白名单列（UpdateOption 文档：多个 opts 以最后一个非空为准）。
	sel := db.Model(entity).Select("*")
	if cols := lastUpdateColumns(opts); len(cols) > 0 {
		sel = db.Model(entity).Select(cols)
	}
	res := sel.Updates(entity)
	return res.RowsAffected, wrapUniqueViolation(res.Error)
}

// lastUpdateColumns 取 opts 中最后一个非空 Columns（UpdateOption 文档约定）。
func lastUpdateColumns(opts []crud.UpdateOption) []string {
	var cols []string
	for _, o := range opts {
		if len(o.Columns) > 0 {
			cols = o.Columns
		}
	}
	return cols
}

// UpdateFields 根据 ID 更新指定字段，回传受影响行数（0 = 记录不存在）。
// fields 的键即写入列（天然列白名单形态）。
// 主键列由 GORM schema 解析（不要求主键列名为 "id"）。
// 自动注入查询装饰器。
func (r *GormRepository[T, ID]) UpdateFields(ctx context.Context, id ID, fields map[string]any) (int64, error) {
	db, err := r.scopedDB(ctx)
	if err != nil {
		return 0, err
	}
	var entity T
	res := db.Model(&entity).
		Where(clause.Eq{Column: clause.PrimaryColumn, Value: id}).
		Updates(fields)
	return res.RowsAffected, wrapUniqueViolation(res.Error)
}

// Delete 根据 ID 删除记录，回传受影响行数（0 = 记录不存在）。
// 主键条件经 clause.PrimaryColumn 由 schema 解析（同 GetByID，不走内联值）。
// 自动注入查询装饰器（按主键路径：漏 scope = 越权删他行）。
func (r *GormRepository[T, ID]) Delete(ctx context.Context, id ID) (int64, error) {
	db, err := r.scopedDB(ctx)
	if err != nil {
		return 0, err
	}
	var entity T
	res := db.Where(clause.Eq{Column: clause.PrimaryColumn, Value: id}).Delete(&entity)
	return res.RowsAffected, res.Error
}

// BatchDelete 批量删除记录，回传受影响行数。自动注入查询装饰器。
func (r *GormRepository[T, ID]) BatchDelete(ctx context.Context, ids []ID) (int64, error) {
	db, err := r.scopedDB(ctx)
	if err != nil {
		return 0, err
	}
	var entity T
	res := db.Where(clause.IN{Column: clause.PrimaryColumn, Values: anyIDs(ids)}).Delete(&entity)
	return res.RowsAffected, res.Error
}

// anyIDs 把 []ID 装箱为 []any（clause.IN.Values 形态）。
func anyIDs[ID comparable](ids []ID) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

// Exists 检查记录是否存在。
// 分页条件不参与判断（存在性语义与页码无关）。
func (r *GormRepository[T, ID]) Exists(ctx context.Context, q *crud.Query) (bool, error) {
	db, scope, err := r.scopedDBWithScope(ctx)
	if err != nil {
		return false, err
	}
	var count int64
	if q != nil {
		// countStatement 剔除排序与 FOR UPDATE:聚合语句带锁子句在
		// PostgreSQL 直接报错、SQLite 语法错误,MySQL 无意义锁行
		db = countStatement(db, q, false, scope)
	}
	if err := db.Model(new(T)).Count(&count).Error; err != nil {
		return false, err
	}
	return count > 0, nil
}

// Count 统计记录数。
// 分页条件不参与统计（计数语义与页码无关）。
// 带 GroupBy 时返回分组数（与 List/PaginateList 的 GroupBy total 同口径）。
func (r *GormRepository[T, ID]) Count(ctx context.Context, q *crud.Query) (int64, error) {
	if q != nil && q.Spec().GroupBy != "" {
		return r.countGrouped(ctx, q)
	}
	db, scope, err := r.scopedDBWithScope(ctx)
	if err != nil {
		return 0, err
	}
	var count int64
	if q != nil {
		// 同 Exists:计数语句不带排序/悲观锁/GroupBy(见 countStatement 注释)
		db = countStatement(db, q, false, scope)
	}
	if err := db.Model(new(T)).Count(&count).Error; err != nil {
		return 0, err
	}
	return count, nil
}

// groupedCountDBs 构造 GroupBy 计数语句：
//
//   - 子查询（sub）带查询装饰器 scope、保留 GroupBy，并显式 Select("1")——
//     不带投影时 GORM 默认 SELECT *，PostgreSQL/MySQL(ONLY_FULL_GROUP_BY)
//     会因非分组列出现在 SELECT 列表而报错；显式 SELECT 1 让子查询按分组产行，
//     外层 count(*) 即分组数；
//   - 外层计数（outer）直接用未套装饰器的基础 db：再调 scopedDB 会把同一
//     行级 scope 二次注入到派生表外层（引用原表列/重复谓词，PG/MySQL 报错或
//     语义漂移）。子查询已带 scope，分组结果已受限，外层只需计数。
func (r *GormRepository[T, ID]) groupedCountDBs(ctx context.Context, q *crud.Query) (sub, outer *gorm.DB, err error) {
	subBase, scope, err := r.scopedDBWithScope(ctx)
	if err != nil {
		return nil, nil, err
	}
	sub = countStatement(subBase.Model(new(T)), q, true, scope).Select("1")
	outer = r.db.WithContext(ctx).Table("(?) AS grouped_count", sub)
	return sub, outer, nil
}

// countGrouped 对分组结果计数（total = 分组数）。与 List/Count 共用同一语句
// 形态，避免两条路径的 total 口径漂移。
func (r *GormRepository[T, ID]) countGrouped(ctx context.Context, q *crud.Query) (int64, error) {
	_, outer, err := r.groupedCountDBs(ctx, q)
	if err != nil {
		return 0, err
	}
	var total int64
	if err := outer.Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// DB 获取底层 gorm.DB。
// ⚠️ 绕过查询装饰器：仅用于确实需要裸语句的场景（迁移、管理脚本），
// 业务查询请走仓储方法，否则 scope 自动注入失效。
func (r *GormRepository[T, ID]) DB() *gorm.DB {
	return r.db
}

// WithTx 返回绑定到指定事务的仓储副本。
// 返回具体类型以保留 DB() 等 GormRepository 特有方法；
// 查询装饰器配置随副本继承（scope 在 tx 之上应用）。
func (r *GormRepository[T, ID]) WithTx(tx *gorm.DB) *GormRepository[T, ID] {
	return &GormRepository[T, ID]{db: tx, cfg: r.cfg}
}

// PaginateList 使用 gormx.Paginate 执行分页查询。
// 包级函数无仓储配置，**不**自动注入查询装饰器——需要 scope 时请用
// Repository.List 或先把 scope 合入传入的 db。
//
// 分页口径（#161）：分页**只由 req 施加**，q 的 Page 不参与语句构造——
// 此前经 ApplyQuery（withPaging: true）把带 LIMIT/OFFSET 的语句交给
// gormx.Paginate，计数语句变成 `SELECT count(*) ... LIMIT 10 OFFSET 10`
// （聚合单行被 OFFSET 跳过 ⇒ page≥2 时 Total 恒为 0，Items 却有数据），
// 且 q.Page 与 req 双套分页在同一语句上叠加、口径随 MergeClause 漂移。
// 条件/投影/预加载/排序/悲观锁照常应用（applySpec 非 forCount 形态），
// 计数与列表共用同一条件面，与 Repository.List 的 countStatement 口径对齐。
func PaginateList[T any](db *gorm.DB, req *pagination.PageRequest, q *crud.Query) (*crud.PageResponse[T], error) {
	resp, err := gormx.Paginate[T](db, req, func(db *gorm.DB) *gorm.DB {
		if q != nil {
			return applySpec(db, q.Spec(), applyOptions{withPaging: false})
		}
		return db
	})
	if err != nil {
		return nil, err
	}
	// gormx.PageResponse 已与 crud.PageResponse 统一为同一类型，直接返回
	return resp, nil
}
