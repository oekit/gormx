// Package openconfig 是 gormx.Open 选项解析与连接装配的内部单源。
//
// 为什么单独成包：OpenOption 的载体类型需要同时被根包与驱动入口子包
// （postgresdrv）使用——入口子包逐节点探活 + 最终装配会打开多条连接，必须
// 把同一组 OpenOption 解析一次后复用同一份配置快照，否则带副作用的选项
// （校验/计数/追加 gorm.Option）会在每条连接上重复执行。解析与装配逻辑
// 放这里后，根包与子包共享同一实现，不增加对外导出面。
//
// 生命周期: Experimental
package openconfig

import (
	"time"

	"github.com/oekit/logx"
	bizerrors "github.com/oekit/pkg/errors"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

var log = logx.Delegating("gormx")

// Config 是 OpenOption 解析后的配置快照（字段与历史根包 openConfig 一一
// 对应，仅改为导出以便模块内子包读取）。
type Config struct {
	GormOptions     []gorm.Option
	MaxIdleConns    int
	MaxOpenConns    int
	ConnLifetime    time.Duration
	ConnIdleTime    time.Duration
	ConfigurePool   bool
	MaxOpenConnsSet bool // WithConnectionPool 显式设置过 MaxOpenConns（#97）
	// #229：逐项 set 标记——此前只传 WithConnMaxIdleTime 也把 configurePool
	// 置真，池配置块用「未设置过的 0」调 SetMaxIdleConns(0)（database/sql
	// 语义 = 不保留任何空闲连接），想清的 stale 连接根本不存在。
	MaxIdleConnsSet bool
	ConnLifetimeSet bool
	ConnIdleTimeSet bool
	Logger          gormLogger.Interface
	// SkipProbe 跳过构造期连通性验证（WithSkipProbe，#262，当前
	// OpenMySQL / OpenMySQLDSN / postgresdrv 消费）。
	SkipProbe bool
}

// ConfigOption 配置 Open 的行为（函数选项模式）。根包 OpenOption 以其为底层
// 类型（type OpenOption func(*openConfig)，openConfig 为 Config 的别名）。
// 命名按仓规 XxxOption（禁止裸 Option，避免多包 co-import 冲突）。
type ConfigOption func(*Config)

// Parse 应用 opts 一次并返回解析后的配置快照。nil 选项被跳过（与历史
// HasSkipProbe 的 nil 容忍口径一致；根包入口此前直接调用 opt(cfg)，但
// 无调用方依赖 nil panic）。
func Parse(opts ...ConfigOption) *Config {
	cfg := &Config{}
	for _, opt := range opts {
		if opt != nil {
			opt(cfg)
		}
	}
	return cfg
}

// Open 用已解析的配置打开数据库连接：应用底层 gorm.Option → 仅对仍为零值
// 的 Logger 补 defaultLogger() → gorm.Open → 按 set 标记下发连接池参数 →
// 连接池静默退化警告。
//
// cfg 在调用期间只读，可在多条连接（逐节点探活 + 最终装配）间安全复用；
// 这正是入口子包「opts 只解析一次」的落点。
func Open(dialector gorm.Dialector, cfg *Config, defaultLogger func() gormLogger.Interface) (*gorm.DB, error) {
	// #268：先应用底层 gorm.Option，再仅对仍为零值的字段补 gormx 默认。
	// gorm.Config 的 Apply 是整结构体覆盖（*config = *c）——此前先设 gormx
	// 默认 Logger 再 Apply，WithGormOptions(&gorm.Config{...}) 会把脱敏 Logger
	// 整块清成 nil（gorm.Open 兜底为 logger.Default，password/token 随 SQL
	// 日志外泄）。WithGormOptions 的语义是「追加底层选项」，不得反向清掉
	// gormx 的默认值。
	gormCfg := gorm.Config{}
	for _, gormOpt := range cfg.GormOptions {
		if err := gormOpt.Apply(&gormCfg); err != nil {
			return nil, bizerrors.Wrapf(err, "apply gorm option")
		}
	}
	switch {
	case cfg.Logger != nil:
		// WithLogger 显式传入的 Logger 原样使用（级别/脱敏配置尊重调用方，
		// 不强制 Info），并优先于 gorm.Option 携带的 Logger——它是 gormx 层
		// 最具体的日志诉求（#106）。
		gormCfg.Logger = cfg.Logger
	case gormCfg.Logger == nil:
		// 两个来源都没提供 Logger 时才补 gormx 默认（安全默认：Warn 级）。
		gormCfg.Logger = defaultLogger()
	}

	db, err := gorm.Open(dialector, &gormCfg)
	if err != nil {
		log.Error("failed opening connection to db", logx.ErrKey, err)
		return nil, err
	}

	if cfg.ConfigurePool {
		sqlDB, err := db.DB()
		if err != nil {
			return nil, err
		}
		// #229：逐项按 set 标记——只传单项 option（如 WithConnMaxIdleTime）
		// 时，未设置的项不再用「零值」下发。database/sql 缺省 MaxIdleConns=2
		// 被 SetMaxIdleConns(0) 覆盖成「不保留任何空闲连接」是本缺口的事故面。
		if cfg.MaxOpenConnsSet {
			sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
		}
		if cfg.MaxIdleConnsSet {
			sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
		}
		if cfg.ConnLifetimeSet {
			sqlDB.SetConnMaxLifetime(cfg.ConnLifetime)
		}
		if cfg.ConnIdleTimeSet && cfg.ConnIdleTime > 0 {
			sqlDB.SetConnMaxIdleTime(cfg.ConnIdleTime)
		}
	}

	// 连接池静默退化守卫（#75/#97）：池配置是 opt-in，不传 WithConnectionPool
	// （或只传 WithConnMaxIdleTime）⇒ MaxOpenConns=0 无上限——「配置能力藏在
	// 库深处 =没人知道它是什么、也就没人能发现它没生效」，出事形态是生产事故
	// （多副本打满 PG max_connections）而非编译错误。WARN 不拦行为（单实例
	// 开发/批处理场景可能确有意为之），把「没生效」变成可见事实。
	//
	// 两形态分案（#97）：maxOpenConns==0 可能是「没传 option」，也可能是
	// 「显式传了 0」（如部署环境没设 DB_MAX_OPEN_CONNS 等 env 时配置值为 0
	// 传到调用点）——两个形态的排查动作完全相反：前者去调用代码补显式配置，
	// 后者调用代码已经写好，要查的是**上游配置项来源**（env/文件是否漏配）。
	// 共用一条文案会把排查者指引到已完好的调用点，方向被带偏。
	switch {
	case cfg.MaxOpenConns > 0:
		// 已配置上限，无事
	case cfg.MaxOpenConnsSet:
		log.Warn("连接池显式配置为 MaxOpenConns=0（database/sql 语义 = 无上限），多副本部署下会打满 PG max_connections（too many clients）——调用点已显式配置，请检查配置项来源（env/文件是否漏配），而非改调用代码")
	default:
		log.Warn("连接池未设置 MaxOpenConns 上限：database/sql 缺省无上限，多副本部署下会打满 PG max_connections（too many clients）——生产部署建议显式 gormx.WithConnectionPool(maxOpen, idle, lifetime)")
	}

	return db, nil
}
