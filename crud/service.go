package crud

import (
	"context"
	"errors"
	"fmt"

	bizerrors "github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/pagination"
)

// ErrNotFound 是记录未找到的哨兵错误。
// GormRepository 将 gorm.ErrRecordNotFound 包装为此错误。
//
// 判定与出口分离：Service 内部判定一律基于 errors.Is(err, ErrNotFound)
// （不受错误映射影响）；对外形态默认包装为 BizCode=404 的 BizError
// （Cause 链保留本哨兵，errors.Is 仍可判），可经 WithErrMapper /
// WithNotFoundErr 替换为消费方码表/哨兵形态（如 40401、gorm.ErrRecordNotFound）。
var ErrNotFound = errors.New("resource not found")

// ErrDuplicateKey 是唯一键冲突的哨兵错误（gormx#181）：mysql 1062 /
// pg SQLSTATE 23505 / sqlite UNIQUE constraint 等驱动方言的原始错误由实现层
// （gormrepo）经 gormx.IsUniqueViolation 命中后以 %w 包装上抛——消费方统一
// errors.Is(err, ErrDuplicateKey) 分型，不再退化到驱动文案子串匹配（文案
// 判定是系统性技术债，见 sqlite_busy.go 与 #160 的 duplicate 误分型事故面）。
// errors.As 对原始驱动错误（如 pgconn.PgError）依然可达：%w 包装保留完整
// 错误链，原始错误的类型化字段不受影响。
var ErrDuplicateKey = errors.New("duplicate key")

// ErrMapperFunc 是 Service 对外错误的映射钩子（同 middleware.SetStatusMapper 哲学）。
// 入参 err 为 crud 按默认规则处理后即将返回的错误：not-found 场景是
// BizCode=404 的 BizError（errors.Is(err, ErrNotFound) 成立），duplicate 等
// 其余错误原样传入。返回非 nil 即以返回值替换对外错误（含哨兵 error 形态）；
// 返回 nil 维持默认——绝不吞错误。
type ErrMapperFunc func(err error) error

// serviceConfig 是 BaseService 的构造配置（NewBaseService 的 ServiceOption 目标）。
type serviceConfig struct {
	// mapErr 对外错误映射钩子；nil = 默认（not-found → BizCode 404）。
	mapErr ErrMapperFunc
	// noOpUpdateAsNotFound：Update 命中 0 行（no-op 更新）按 not-found 处理。
	noOpUpdateAsNotFound bool
}

// ServiceOption 配置 BaseService（命名对齐仓内硬规则，避免裸 Option）。
type ServiceOption func(*serviceConfig)

// WithNotFoundErr 把 **not-found** 对外错误固定替换为 err（消费方哨兵或
// 自有码表 BizError，如 bizerrors.NewBizErrorWithStatus(40401, 404, "...")）。
// 只替换 not-found（errors.Is(err, ErrNotFound) 命中）：duplicate 等其余
// 错误**原样上抛**——旧实现无条件替换全部错误（mapErr 恒返回 err），唯一键
// 冲突（duplicate/409 语义）被伪装成 not-found 404，gormx.IsUniqueViolation
// 判据随之恒 false（#160）。duplicate 等非 not-found 错误的码表映射请用
// WithErrMapper（契约见 crud/doc.go）。
// err 为 nil 时视为不替换（维持默认 BizCode 404，绝不把 not-found 吞成 nil）。
// 与 WithErrMapper 共用同一槽位，后设置者生效。
func WithNotFoundErr(err error) ServiceOption {
	return func(c *serviceConfig) {
		c.mapErr = func(in error) error {
			if errors.Is(in, ErrNotFound) {
				return err
			}
			return in
		}
	}
}

// WithErrMapper 注入错误映射钩子：把 not-found / duplicate 等对外错误映射进
// 消费方自有码表（含哨兵 error 形态），不改 crud 内部判定路径（内部仍按
// errors.Is(err, ErrNotFound) 判 not-found）。
// 与 WithNotFoundErr 共用同一槽位，后设置者生效。
func WithErrMapper(fn ErrMapperFunc) ServiceOption {
	return func(c *serviceConfig) { c.mapErr = fn }
}

// WithNoOpUpdateAsNotFound 把 Update 的 0 行更新按 not-found 处理
// （zeus 契约「rows==0 → 404」）。0 行更新 = no-op（读步已确认行存在，写步
// 未命中/未改变，MySQL 同值更新计 0 行）。
// 默认（未设置）0 行更新视为成功——「行不存在」只在读步 ErrNotFound
// 判定处返回，不把 no-op 误报成 not-found。
func WithNoOpUpdateAsNotFound() ServiceOption {
	return func(c *serviceConfig) { c.noOpUpdateAsNotFound = true }
}

// PageResponse 分页查询结果（pkg/pagination 统一信封的别名，
// 与 data/gormx 的分页契约一致）。
type PageResponse[T any] = pagination.PageResponse[T]

// Service 是通用 Service 接口。ID 为实体主键类型（int64 自增、string 文本主键等，
// 与 Repository 的 ID 同一类型）。
type Service[T any, ID comparable, CreateReq, UpdateReq any] interface {
	// Create 创建记录。
	Create(ctx context.Context, req *CreateReq) (*T, error)

	// Get 根据 ID 获取记录。
	Get(ctx context.Context, id ID) (*T, error)

	// GetOne 根据查询条件获取单条记录。
	GetOne(ctx context.Context, q *Query) (*T, error)

	// List 查询列表（分页）。
	List(ctx context.Context, q *Query) (*PageResponse[T], error)

	// Update 更新记录。
	Update(ctx context.Context, id ID, req *UpdateReq) (*T, error)

	// Delete 删除记录。
	Delete(ctx context.Context, id ID) error
}

// BaseService 是通用 Service 基类。
// 提供基础 CRUD 逻辑，可通过 Hook 函数扩展。
type BaseService[T any, ID comparable, CreateReq, UpdateReq any] struct {
	repo Repository[T, ID]
	cfg  serviceConfig

	// updateColumns 是 Update 写入的列白名单（SetUpdateColumns）；
	// 空 = 全字段覆写。
	updateColumns []string

	// Hook 函数
	beforeCreate   func(ctx context.Context, req *CreateReq, entity *T) error
	afterCreate    func(ctx context.Context, entity *T) error
	beforeUpdate   func(ctx context.Context, id ID, req *UpdateReq, entity *T) error
	beforeUpdateTx func(ctx context.Context, id ID, req *UpdateReq, entity *T, txRepo Repository[T, ID]) error
	afterUpdate    func(ctx context.Context, entity *T) error
	afterUpdateTx  func(ctx context.Context, entity *T, txRepo Repository[T, ID]) error
	beforeDelete   func(ctx context.Context, id ID) error
	beforeDeleteTx func(ctx context.Context, id ID, txRepo Repository[T, ID]) error
	afterDelete    func(ctx context.Context, id ID) error
	afterDeleteTx  func(ctx context.Context, id ID, txRepo Repository[T, ID]) error
	toEntity       func(req *CreateReq) *T
	updateEntity   func(entity *T, req *UpdateReq)
}

// NewBaseService 创建通用 Service 实例。
// opts 配置 not-found 错误映射（WithNotFoundErr / WithErrMapper）与
// no-op 更新口径（WithNoOpUpdateAsNotFound）。
// 存量 int64 主键调用点迁移：NewBaseService[T, CreateReq, UpdateReq] →
// NewBaseService[T, int64, CreateReq, UpdateReq]。
func NewBaseService[T any, ID comparable, CreateReq, UpdateReq any](repo Repository[T, ID], opts ...ServiceOption) *BaseService[T, ID, CreateReq, UpdateReq] {
	cfg := serviceConfig{}
	for _, o := range opts {
		o(&cfg)
	}
	return &BaseService[T, ID, CreateReq, UpdateReq]{
		repo: repo,
		cfg:  cfg,
	}
}

// outErr 是全部对外错误出口的统一收口：经 ErrMapperFunc 可替换为消费方
// 码表/哨兵形态。mapErr 返回 nil 时维持默认错误（绝不吞错误）。
func (s *BaseService[T, ID, C, U]) outErr(err error) error {
	if err == nil {
		return nil
	}
	if s.cfg.mapErr != nil {
		if mapped := s.cfg.mapErr(err); mapped != nil {
			return mapped
		}
	}
	return err
}

// notFoundError 把内部 not-found 哨兵包装为对外错误（默认 BizCode=404 的
// BizError，Cause 链保留 ErrNotFound，errors.Is 可判），再经 outErr 映射。
func (s *BaseService[T, ID, C, U]) notFoundError(err error) error {
	return s.outErr(bizerrors.WrapBizErrorWithStatus(404, 404, "resource not found", err))
}

// updateWriteOptions 把服务层的写入列白名单透传为 repo.Update 的 UpdateOption。
func (s *BaseService[T, ID, C, U]) updateWriteOptions() []UpdateOption {
	if len(s.updateColumns) == 0 {
		return nil
	}
	return []UpdateOption{{Columns: s.updateColumns}}
}

// SetToEntity 设置 CreateReq → Entity 的转换函数。
// 如果不设置，默认需要类型断言或手动处理。
func (s *BaseService[T, ID, C, U]) SetToEntity(fn func(req *C) *T) *BaseService[T, ID, C, U] {
	s.toEntity = fn
	return s
}

// SetUpdateEntity 设置 UpdateReq → Entity 的字段更新函数。
func (s *BaseService[T, ID, C, U]) SetUpdateEntity(fn func(entity *T, req *U)) *BaseService[T, ID, C, U] {
	s.updateEntity = fn
	return s
}

// SetUpdateColumns 设置 Update 写入的列白名单（immutable 列保护）。
// 非空时 Update 只写白名单内的列（含零值列），白名单外的列绝不落库——
// updateEntity 对 immutable 列（如字典 type）的修改在写入时被忽略；
// 空（未设置，缺省）维持全字段覆写。透传 repo.Update 的 UpdateOption{Columns}。
func (s *BaseService[T, ID, C, U]) SetUpdateColumns(cols ...string) *BaseService[T, ID, C, U] {
	s.updateColumns = cols
	return s
}

// SetBeforeCreate 设置创建前 Hook。
func (s *BaseService[T, ID, C, U]) SetBeforeCreate(fn func(ctx context.Context, req *C, entity *T) error) *BaseService[T, ID, C, U] {
	s.beforeCreate = fn
	return s
}

// SetAfterCreate 设置创建后 Hook。
func (s *BaseService[T, ID, C, U]) SetAfterCreate(fn func(ctx context.Context, entity *T) error) *BaseService[T, ID, C, U] {
	s.afterCreate = fn
	return s
}

// SetBeforeUpdate 设置更新前 Hook。
//
// ⚠️ 事务路径警示（gormx#344）：当仓储实现 [TxRepository] 时，本钩子在
// RunInTx 事务内部执行，但旧签名拿不到事务句柄。**禁止**在其中通过外部仓储或
// 外部 *gorm.DB 触碰数据库——读同行会经 MVCC 拿到已提交旧值，写同行会等待
// 当前事务持有的 FOR UPDATE 行锁造成自阻塞（MySQL 挂满锁等待超时，PostgreSQL
// 默认 lock_timeout=0 下无界挂死并耗尽连接池），写他行会在事务外独立连接
// 立即提交而不随主事务回滚。
//
// 纯内存校验 / 无 DB I/O 场景可继续使用本钩子；需要在事务内执行 DB I/O 请
// 改用 [BaseService.SetBeforeUpdateTx]。与 SetBeforeUpdateTx 同时设置时，
// 先执行 beforeUpdate，再执行 beforeUpdateTx。
func (s *BaseService[T, ID, C, U]) SetBeforeUpdate(fn func(ctx context.Context, id ID, req *U, entity *T) error) *BaseService[T, ID, C, U] {
	s.beforeUpdate = fn
	return s
}

// SetBeforeUpdateTx 设置事务感知的更新前 Hook（gormx#344）。
//
// txRepo 参数契约：当仓储实现 [TxRepository] 时，txRepo 是绑定到当前事务的
// 仓储视图——经 txRepo 的读写与本条 Update 共享同一事务、不会自阻塞，且钩子
// 或后续写入返回错误时整事务一并回滚；当仓储不支持 [TxRepository] 时，txRepo
// 回退为当前无事务仓储实例。
// 与 [BaseService.SetBeforeUpdate] 同时设置时，先执行 beforeUpdate，再执行
// beforeUpdateTx。
func (s *BaseService[T, ID, C, U]) SetBeforeUpdateTx(fn func(ctx context.Context, id ID, req *U, entity *T, txRepo Repository[T, ID]) error) *BaseService[T, ID, C, U] {
	s.beforeUpdateTx = fn
	return s
}

// SetAfterUpdate 设置更新后 Hook。
//
// ⚠️ 事务路径警示（gormx#344）：当仓储实现 [TxRepository] 时，本钩子在
// RunInTx 事务内部执行，但旧签名拿不到事务句柄。**禁止**在其中通过外部仓储或
// 外部 *gorm.DB 触碰数据库——读同行会拿到已提交旧值，写同行会等待当前事务
// 持有的行锁造成自阻塞（PostgreSQL 默认 lock_timeout=0 下无限等待），写他行
// 会在事务外独立提交、主事务回滚时不随回滚。
//
// 纯内存处理 / 无 DB I/O 场景可继续使用本钩子；需要在事务内执行 DB I/O 请
// 改用 [BaseService.SetAfterUpdateTx]；需要在事务提交后发外部通知、事件或
// 缓存失效的动作，应在 Update 成功返回后执行（不放在事务钩子内）。
// 与 SetAfterUpdateTx 同时设置时，先执行 afterUpdate，再执行 afterUpdateTx。
func (s *BaseService[T, ID, C, U]) SetAfterUpdate(fn func(ctx context.Context, entity *T) error) *BaseService[T, ID, C, U] {
	s.afterUpdate = fn
	return s
}

// SetAfterUpdateTx 设置事务感知的更新后 Hook（gormx#344）。
//
// txRepo 参数契约：当仓储实现 [TxRepository] 时，txRepo 是绑定到当前事务的
// 仓储视图——经 txRepo.GetByID 可读到刚更新的新值，经 txRepo 写同行不阻塞，
// 且钩子返回错误时原更新与钩子内通过 txRepo 所做写入一并回滚；当仓储不支持
// [TxRepository] 时，txRepo 回退为当前无事务仓储实例。
// 与 [BaseService.SetAfterUpdate] 同时设置时，先执行 afterUpdate，再执行
// afterUpdateTx。
func (s *BaseService[T, ID, C, U]) SetAfterUpdateTx(fn func(ctx context.Context, entity *T, txRepo Repository[T, ID]) error) *BaseService[T, ID, C, U] {
	s.afterUpdateTx = fn
	return s
}

// SetBeforeDelete 设置删除前 Hook。
//
// ⚠️ 事务路径警示（gormx#343 / #344）：当仓储实现 [TxRepository] 时，本钩子
// 在 RunInTx 事务内部执行，但旧签名拿不到事务句柄。**禁止**在其中通过外部
// 仓储或外部 *gorm.DB 触碰数据库——写他行不随回滚，读写同行与事务隔离状态
// 不一致或阻塞。
//
// 纯内存校验 / 无 DB I/O 场景可继续使用本钩子；需要在事务内执行 DB I/O 请
// 改用 [BaseService.SetBeforeDeleteTx]。与 SetBeforeDeleteTx 同时设置时，
// 先执行 beforeDelete，再执行 beforeDeleteTx。
func (s *BaseService[T, ID, C, U]) SetBeforeDelete(fn func(ctx context.Context, id ID) error) *BaseService[T, ID, C, U] {
	s.beforeDelete = fn
	return s
}

// SetBeforeDeleteTx 设置事务感知的删除前 Hook（gormx#344）。
//
// txRepo 参数契约：当仓储实现 [TxRepository] 时，txRepo 是绑定到当前事务的
// 仓储视图——钩子或后续删除失败时，钩子内经 txRepo 所做写入随整事务回滚；
// 当仓储不支持 [TxRepository] 时，txRepo 回退为当前无事务仓储实例。
// 与 [BaseService.SetBeforeDelete] 同时设置时，先执行 beforeDelete，再执行
// beforeDeleteTx。
func (s *BaseService[T, ID, C, U]) SetBeforeDeleteTx(fn func(ctx context.Context, id ID, txRepo Repository[T, ID]) error) *BaseService[T, ID, C, U] {
	s.beforeDeleteTx = fn
	return s
}

// SetAfterDelete 设置删除后 Hook。
//
// ⚠️ 事务路径警示（gormx#343 / #344）：当仓储实现 [TxRepository] 时，本钩子
// 在 RunInTx 事务内部执行，钩子报错会回滚删除；但旧签名拿不到事务句柄。
// **禁止**在其中通过外部仓储或外部 *gorm.DB 触碰数据库——读同行拿到删除前
// 旧值，写同行会等待当前事务持有的行锁造成自阻塞（PostgreSQL 默认无界等待），
// 写他行会在事务外独立提交、主事务回滚时不随回滚。
//
// 纯内存处理 / 无 DB I/O 场景可继续使用本钩子；需要在事务内执行 DB I/O 请
// 改用 [BaseService.SetAfterDeleteTx]；需要在事务提交后发外部通知、事件或
// 缓存失效的动作，应在 Delete 成功返回后执行（不放在事务钩子内）。
// 与 SetAfterDeleteTx 同时设置时，先执行 afterDelete，再执行 afterDeleteTx。
func (s *BaseService[T, ID, C, U]) SetAfterDelete(fn func(ctx context.Context, id ID) error) *BaseService[T, ID, C, U] {
	s.afterDelete = fn
	return s
}

// SetAfterDeleteTx 设置事务感知的删除后 Hook（gormx#344）。
//
// txRepo 参数契约：当仓储实现 [TxRepository] 时，txRepo 是绑定到当前事务的
// 仓储视图——经 txRepo.GetByID 可观测到目标行已删除（ErrNotFound），且钩子
// 返回错误时目标行的删除与钩子内经 txRepo 所做写入整体回滚；当仓储不支持
// [TxRepository] 时，txRepo 回退为当前无事务仓储实例。
// 与 [BaseService.SetAfterDelete] 同时设置时，先执行 afterDelete，再执行
// afterDeleteTx。
func (s *BaseService[T, ID, C, U]) SetAfterDeleteTx(fn func(ctx context.Context, id ID, txRepo Repository[T, ID]) error) *BaseService[T, ID, C, U] {
	s.afterDeleteTx = fn
	return s
}

// Create 创建记录。
// 必须通过 SetToEntity 设置转换函数，否则返回错误。
func (s *BaseService[T, ID, C, U]) Create(ctx context.Context, req *C) (*T, error) {
	if s.toEntity == nil {
		return nil, s.outErr(bizerrors.New("crud: toEntity converter not set; call SetToEntity before Create"))
	}
	entity := s.toEntity(req)

	if s.beforeCreate != nil {
		if err := s.beforeCreate(ctx, req, entity); err != nil {
			return nil, s.outErr(err)
		}
	}

	if err := s.repo.Create(ctx, entity); err != nil {
		return nil, s.outErr(err)
	}

	if s.afterCreate != nil {
		if err := s.afterCreate(ctx, entity); err != nil {
			return nil, s.outErr(err)
		}
	}

	return entity, nil
}

// Get 根据 ID 获取记录。
// 记录不存在 → not-found 对外错误（默认 BizCode=404，可经 WithErrMapper /
// WithNotFoundErr 映射进消费方码表）。
func (s *BaseService[T, ID, C, U]) Get(ctx context.Context, id ID) (*T, error) {
	entity, err := s.repo.GetByID(ctx, id)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, s.notFoundError(err)
		}
		return nil, s.outErr(err)
	}
	return entity, nil
}

// GetOne 根据查询条件获取单条记录。
// 记录不存在 → not-found 对外错误（口径同 Get）。
func (s *BaseService[T, ID, C, U]) GetOne(ctx context.Context, q *Query) (*T, error) {
	entity, err := s.repo.GetOne(ctx, q)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil, s.notFoundError(err)
		}
		return nil, s.outErr(err)
	}
	return entity, nil
}

// List 查询列表（分页）。
// 分页字段为诚实语义：当 q 为 nil 或未调用 Page() 时，查询为全量
// （未分页），返回的 Page/PageSize 为 0 —— 不假装默认 Page=1/PageSize=20
// 误导调用方把全量数据当有界结果处理。
//
// 溢出回退的回显一致性（#246，与 gormx.Paginate 的 #233 同口径）：仓储实现
// 经 PageRequest.Offset()/Policy.Offset 的乘法前溢出保护对溢出页码回退
// 第一页（LIMIT pageSize OFFSET 0），Service 信封必须回显**实际服务的页**，
// 不再自称超大页码——判据即 pkg/pagination 的 offsetOverflows（gormx#248
// 起两处统一走 ServedPage 单点，不再各自手写）。未溢出但超出数据范围的
// 页码（如 25 行数据请求 page=999999）不回退：该页实际服务为空集，信封
// 照实回显请求页码。
func (s *BaseService[T, ID, C, U]) List(ctx context.Context, q *Query) (*PageResponse[T], error) {
	list, total, err := s.repo.List(ctx, q)
	if err != nil {
		return nil, s.outErr(err)
	}

	// 未分页（q 为 nil 或未设置 Page）时 Page/PageSize = 0，表示"未分页"。
	page, pageSize := 0, 0
	if q != nil && q.GetPage() != nil {
		page = q.GetPage().Page
		pageSize = q.GetPage().PageSize
	}

	// 信封计算单源（gormx#248，消费 pkg v0.54.0）：Pages 用
	// pkg/pagination.ComputePages（整数 ceil + 饱和，替代此前手写的
	// (total+pageSize-1)/pageSize），溢出回显页码用 pkg/pagination.ServedPage
	// （#246 判据 offsetOverflows 的 pkg 单点，替代此前手写的乘法前判）。
	// 与 gormx.Paginate（pagination.go）同一对原语，两份本地口径就此删除。
	// 既有语义保持：未分页（pageSize=0）⇒ pages=0（2026-09-06 复审修复：
	// 原实现漏填，经 crudh 暴露的列表 API pages 字段恒为 0）；溢出页码回显
	// 第一页（#246），未溢出的超范围页码照实回显。
	pages := pagination.ComputePages(total, pageSize)
	servedPage := pagination.ServedPage(page, pageSize)

	return &PageResponse[T]{
		Items:    list,
		Total:    total,
		Page:     servedPage,
		PageSize: pageSize,
		Pages:    pages,
	}, nil
}

// Update 更新记录。
// 必须通过 SetUpdateEntity 设置字段更新函数：未设置时返回错误，
// 不再静默执行一次无变更的 Save 并"成功"（与 Create 的 SetToEntity
// 约束对称）。
//
// 并发语义：repo 实现 [TxRepository] 时走"事务 + FOR UPDATE
// 行锁读"，消除并发 Update 同一 id 的丢更新（lost update）；beforeUpdate /
// afterUpdate 及其 Tx 变体钩子均在事务内执行——任一步失败整体回滚，不再出现
// "钩子报错但写已提交"。仓储不支持事务能力时回退为无锁读-改-写（原语义）。
//
// ⚠️ 钩子 DB I/O 警示（gormx#344）：事务路径下旧签名钩子（SetBeforeUpdate /
// SetAfterUpdate）拿不到事务句柄，禁止在其中通过外部仓储/*gorm.DB 触碰数据库
// （读得旧值、写同行自阻塞 PG 无界、写他行不随回滚）；事务内 DB I/O 一律使用
// SetBeforeUpdateTx / SetAfterUpdateTx，提交后发外部通知/缓存失效请在 Update
// 成功返回后执行。
func (s *BaseService[T, ID, C, U]) Update(ctx context.Context, id ID, req *U) (*T, error) {
	if txRepo, ok := s.repo.(TxRepository[T, ID]); ok {
		return s.updateInTx(ctx, txRepo, id, req)
	}
	return s.updateNoTx(ctx, id, req)
}

// applyUpdate 是 Update 两条路径共用的五步管线（#173 收敛单源，#344 透传事务仓储）：
// 读行 → beforeUpdate / beforeUpdateTx → updateEntity 转换 → repo.Update
// （含 no-op 口径）→ afterUpdate / afterUpdateTx。两条路径的差异只剩：
//
//   - repo：事务路径传绑定同一事务的 txRepo，无事务路径传 s.repo；
//   - load：事务路径传 GetByIDForUpdate（行锁读），无事务路径传 GetByID。
//
// 错误一律原样上抛，not-found / outErr 映射由调用方出口 updateOutErr 统一
// 处理（事务路径在 RunInTx 返回后映射，无事务路径直接映射——两出口同判据）。
func (s *BaseService[T, ID, C, U]) applyUpdate(
	ctx context.Context,
	id ID,
	req *U,
	repo Repository[T, ID],
	load func() (*T, error),
) (*T, error) {
	entity, err := load()
	if err != nil {
		return nil, err
	}

	if s.beforeUpdate != nil {
		if hookErr := s.beforeUpdate(ctx, id, req, entity); hookErr != nil {
			return nil, hookErr
		}
	}
	if s.beforeUpdateTx != nil {
		if hookErr := s.beforeUpdateTx(ctx, id, req, entity, repo); hookErr != nil {
			return nil, hookErr
		}
	}

	// 回归修复：忘 SetUpdateEntity 时持久化层只会得到一次无变更的 Save，
	// 必须显式报错而不是假成功。检查顺序两条路径一致（读行 → beforeUpdate
	// → beforeUpdateTx → updateEntity）。
	if s.updateEntity == nil {
		return nil, bizerrors.New("crud: updateEntity converter not set; call SetUpdateEntity before Update")
	}
	s.updateEntity(entity, req)

	rows, err := repo.Update(ctx, entity, s.updateWriteOptions()...)
	if err != nil {
		return nil, err
	}
	if rows == 0 && s.cfg.noOpUpdateAsNotFound {
		// no-op 口径：0 行 → not-found（事务路径随整体回滚；默认口径下
		// 视为成功，不误报）
		return nil, fmt.Errorf("%w: id=%v", ErrNotFound, id)
	}

	if s.afterUpdate != nil {
		if hookErr := s.afterUpdate(ctx, entity); hookErr != nil {
			return nil, hookErr
		}
	}
	if s.afterUpdateTx != nil {
		if hookErr := s.afterUpdateTx(ctx, entity, repo); hookErr != nil {
			return nil, hookErr
		}
	}
	return entity, nil
}

// updateOutErr 是 Update / Delete 路径共用的对外错误出口（#173 收敛后单源）：
// not-found 哨兵 → notFoundError（默认 BizCode=404），其余经 outErr 映射。
func (s *BaseService[T, ID, C, U]) updateOutErr(err error) error {
	if errors.Is(err, ErrNotFound) {
		return s.notFoundError(err)
	}
	return s.outErr(err)
}

// updateInTx 事务路径：行锁读 → 业务转换 → 写入，原子提交。
// found 语义：ErrNotFound 只在读步「确实无行」时返回；写步命中 0 行（no-op）
// 按 WithNoOpUpdateAsNotFound 口径处理（默认视为成功）。
func (s *BaseService[T, ID, C, U]) updateInTx(ctx context.Context, txRepo TxRepository[T, ID], id ID, req *U) (*T, error) {
	var result *T
	err := txRepo.RunInTx(ctx, func(repo Repository[T, ID]) error {
		lockRepo, ok := repo.(TxRepository[T, ID])
		if !ok {
			return bizerrors.New("crud: tx repo does not implement TxRepository")
		}
		entity, applyErr := s.applyUpdate(ctx, id, req, repo,
			func() (*T, error) { return lockRepo.GetByIDForUpdate(ctx, id) },
		)
		if applyErr != nil {
			return applyErr // 入事务：任一步失败整体回滚（含 afterUpdate / afterUpdateTx 钩子）
		}
		result = entity
		return nil
	})
	if err != nil {
		return nil, s.updateOutErr(err)
	}
	return result, nil
}

// updateNoTx 无事务回退路径（仓储不支持 TxRepository 时的原语义）。
// found 语义：ErrNotFound 只在读步「确实无行」时返回；写步命中 0 行（no-op）
// 按 WithNoOpUpdateAsNotFound 口径处理（默认视为成功）。
func (s *BaseService[T, ID, C, U]) updateNoTx(ctx context.Context, id ID, req *U) (*T, error) {
	entity, err := s.applyUpdate(ctx, id, req, s.repo,
		func() (*T, error) { return s.repo.GetByID(ctx, id) },
	)
	if err != nil {
		return nil, s.updateOutErr(err)
	}
	return entity, nil
}

// Delete 删除记录。
// found 语义：DELETE 的 RowsAffected 无 no-op 歧义（0 行 = 确实无行），
// 记录不存在时返回 not-found 对外错误（默认 BizCode=404，可经 WithErrMapper /
// WithNotFoundErr 映射），不再对不存在的记录静默成功；afterDelete /
// afterDeleteTx 只在实际删除后执行。
//
// 事务语义（gormx#343）：与 Update 对称——repo 实现 [TxRepository] 时走
// deleteInTx，将 beforeDelete / beforeDeleteTx → repo.Delete → rows==0 判
// ErrNotFound → afterDelete / afterDeleteTx 整条管线包入 RunInTx，任一步
// 失败整体回滚（不再出现"afterDelete 报错但行已删除提交，重试撞 404"）。
// 仓储不支持 [TxRepository] 时回退为无事务原路径（deleteNoTx）。
//
// ⚠️ 钩子 DB I/O 警示（gormx#344）：事务路径下旧签名钩子（SetBeforeDelete /
// SetAfterDelete）拿不到事务句柄，禁止在其中通过外部仓储/*gorm.DB 触碰数据库
// （读得旧值、写同行自阻塞 PG 无界、写他行不随回滚）；事务内 DB I/O 一律使用
// SetBeforeDeleteTx / SetAfterDeleteTx，提交后发外部通知/缓存失效请在 Delete
// 成功返回后执行。
func (s *BaseService[T, ID, C, U]) Delete(ctx context.Context, id ID) error {
	if txRepo, ok := s.repo.(TxRepository[T, ID]); ok {
		return s.deleteInTx(ctx, txRepo, id)
	}
	return s.deleteNoTx(ctx, id)
}

// applyDelete 是 Delete 两条路径共用的执行管线（gormx#343 / #344，对齐 applyUpdate）：
// beforeDelete → beforeDeleteTx → repo.Delete → rows==0 判 ErrNotFound →
// afterDelete → afterDeleteTx。
// 错误一律原样上抛，not-found / outErr 映射由调用方出口 updateOutErr 统一处理。
func (s *BaseService[T, ID, C, U]) applyDelete(
	ctx context.Context,
	id ID,
	repo Repository[T, ID],
) error {
	if s.beforeDelete != nil {
		if err := s.beforeDelete(ctx, id); err != nil {
			return err
		}
	}
	if s.beforeDeleteTx != nil {
		if err := s.beforeDeleteTx(ctx, id, repo); err != nil {
			return err
		}
	}

	rows, err := repo.Delete(ctx, id)
	if err != nil {
		return err
	}
	if rows == 0 {
		return fmt.Errorf("%w: id=%v", ErrNotFound, id)
	}

	if s.afterDelete != nil {
		if hookErr := s.afterDelete(ctx, id); hookErr != nil {
			return hookErr
		}
	}
	if s.afterDeleteTx != nil {
		if hookErr := s.afterDeleteTx(ctx, id, repo); hookErr != nil {
			return hookErr
		}
	}
	return nil
}

// deleteInTx 事务路径（gormx#343）：before/after 钩子与删除操作同处 RunInTx
// 事务内，任一步失败整体回滚。
func (s *BaseService[T, ID, C, U]) deleteInTx(ctx context.Context, txRepo TxRepository[T, ID], id ID) error {
	if err := txRepo.RunInTx(ctx, func(repo Repository[T, ID]) error {
		return s.applyDelete(ctx, id, repo)
	}); err != nil {
		return s.updateOutErr(err)
	}
	return nil
}

// deleteNoTx 无事务回退路径（仓储不支持 TxRepository 时的原语义）。
func (s *BaseService[T, ID, C, U]) deleteNoTx(ctx context.Context, id ID) error {
	if err := s.applyDelete(ctx, id, s.repo); err != nil {
		return s.updateOutErr(err)
	}
	return nil
}
