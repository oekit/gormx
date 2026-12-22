package gormx

import (
	"time"

	"github.com/oekit/gormx/internal/openconfig"
	"github.com/oekit/logx"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

var gormLog = logx.Delegating("gormx")

// OpenOption 配置 Open 的行为（函数选项模式）。
type OpenOption func(*openConfig)

// openConfig 是选项解析结果的别名（实现单源在 internal/openconfig，供
// postgresdrv 等模块内入口子包复用同一快照，避免选项重复应用）。
type openConfig = openconfig.Config

// WithLogger 替换 Open 注入的默认 Logger（如带列级脱敏的自定义实例，
// #106：gormx.NewDefaultLogger(gormx.WithRedactColumns("password", ...))）。
// 传入的 Logger **原样使用**（不再强制 Info 级——级别与脱敏配置尊重调用方）。
func WithLogger(l gormLogger.Interface) OpenOption {
	return func(c *openConfig) {
		c.Logger = l
	}
}

// WithSkipProbe 跳过构造期连通性验证（#262，当前 OpenMySQL / OpenMySQLDSN /
// postgresdrv 消费——构造后的显式 Ping）。仅供测试 / 离线场景使用，生产
// 路径不要关闭：构造期 Ping 是「配置错连 / 服务不可达却带着死实例继续跑」
// 的最后防线。注意跳过的只是入口子包追加的验证，gorm.Open 自身的自动
// Ping 行为不变（需要跳过它时传
// WithGormOptions(&gorm.Config{DisableAutomaticPing: true})）。
func WithSkipProbe() OpenOption {
	return func(c *openConfig) {
		c.SkipProbe = true
	}
}

// HasSkipProbe 报告 opts 中是否包含 WithSkipProbe。
//
// ⚠️ 本函数会把 opts 应用一遍以读取开关（OpenOption 是函数值，无法只做
// 静态判别）。gormx 内部入口与 postgresdrv 已改为「解析一次、复用配置
// 快照」，不再调用本函数；外部调用方若自行先 HasSkipProbe 再 Open，带
// 副作用的选项仍会被应用两次——需要避免时请改用单次打开的入口，或只
// 传内置幂等选项。
func HasSkipProbe(opts ...OpenOption) bool {
	return parseOpenOptions(opts...).SkipProbe
}

// parseOpenOptions 应用 opts 一次并返回配置快照。所有 gormx 入口共用此
// 函数：解析一次后把同一份 *openConfig 传给逐节点探活与最终装配，避免
// OpenOption 副作用重复执行。
func parseOpenOptions(opts ...OpenOption) *openConfig {
	return openconfig.Parse(toOpenconfigOptions(opts)...)
}

// toOpenconfigOptions 把根包 OpenOption（func(*openConfig)）转为
// internal/openconfig.ConfigOption（func(*openconfig.Config)）；openConfig 是
// openconfig.Config 的别名，底层类型一致，转换零成本。
func toOpenconfigOptions(opts []OpenOption) []openconfig.ConfigOption {
	out := make([]openconfig.ConfigOption, len(opts))
	for i, opt := range opts {
		out[i] = openconfig.ConfigOption(opt)
	}
	return out
}

// openWithConfig 用已解析配置打开连接；不做选项解析，可被多条连接复用。
func openWithConfig(dialector gorm.Dialector, cfg *openConfig) (*gorm.DB, error) {
	return openconfig.Open(dialector, cfg, func() gormLogger.Interface { return NewDefaultLogger() })
}

// WithGormOptions 追加底层 gorm.Option（如
// &gorm.Config{SkipDefaultTransaction: true}）。
//
// ⚠️ gorm.Config 的 Apply 是**整结构体覆盖**（*config = *c）：多个
// *gorm.Config 同时传入时后者会整体覆盖前者，请合并成一个传入。
// gormx 在应用完所有 gorm.Option 之后才补默认值（#268）：WithLogger 传入的
// 脱敏 Logger 不会被 WithGormOptions 清掉；未显式提供 Logger 时保留
// gorm.Option 自带的 Logger，两者都缺省才使用 gormx 默认 Logger。
func WithGormOptions(opts ...gorm.Option) OpenOption {
	return func(c *openConfig) {
		c.GormOptions = append(c.GormOptions, opts...)
	}
}

// WithConnectionPool 配置连接池参数。
//
// ⚠️ 参数顺序与 database/sql 习惯对齐（#76）：**maxOpen 在前**，同
// SetMaxOpenConns / SetMaxIdleConns 的声明次序（db 主资源在先、池缓存次之）。
// v0.8.0 及以前是 idle 在前——传反不报错、只会静默把 MaxOpenConns 设成 idle 值
// （idle > open 的组合 database/sql 不报错，行为是 idle 永远达不成）。
func WithConnectionPool(maxOpenConns, maxIdleConns int, connMaxLifetime time.Duration) OpenOption {
	return func(c *openConfig) {
		c.MaxOpenConns = maxOpenConns
		c.MaxIdleConns = maxIdleConns
		c.ConnLifetime = connMaxLifetime
		c.ConfigurePool = true
		c.MaxOpenConnsSet = true
		c.MaxIdleConnsSet = true
		c.ConnLifetimeSet = true
	}
}

// WithConnMaxIdleTime 配置连接最大空闲时间。
// 空闲超过此时间的连接会被关闭，防止 stale 连接积累。
func WithConnMaxIdleTime(d time.Duration) OpenOption {
	return func(c *openConfig) {
		c.ConnIdleTime = d
		c.ConnIdleTimeSet = true
		c.ConfigurePool = true
	}
}

// Open 使用指定的 dialector 打开数据库连接，自动注入默认日志。
//
// 默认行为：
//   - 注入默认 Logger（**Warn 级别**：仅慢查询/错误 SQL 记日志；默认不输出
//     全量 SQL，避免绑定值随日志外泄）
//   - 零 tracing 注入：需要 SQL Span 经 github.com/oekit/tracing/gormotel
//     显式挂载
//
// ⚠️ **Info 级 SQL 日志含完整绑定值**（#106）：INSERT/UPDATE 的 VALUES
// 全量进日志（password/token/request_body 等敏感列随写路径外泄，日志采集
// 外送进一步放大泄漏面）。排障确需全量 SQL 时显式打开 Info，并强烈建议
// 同时用 WithRedactColumns 脱敏：
//
//	db, err := gormx.Open(mysql.Open(dsn), gormx.WithLogger(
//	    gormx.NewDefaultLogger(gormx.WithRedactColumns("password", "token")).
//	        LogMode(gormLogger.Info)))
//
// ⚠️ 连接池配置是 **opt-in**（#75）：不传 WithConnectionPool ⇒ MaxOpenConns=0
// （database/sql 缺省，**无上限**）——多副本部署下必然打满 PG max_connections
// （too many clients）。Open 对 MaxOpenConns=0 打 WARN 且**区分两形态**（#97）：
// 未传 option（去调用代码补显式配置）vs 显式传 0（去查上游配置项来源）；
// 生产部署必须显式配置：
//
//	db, err := gormx.Open(
//	    mysql.Open(dsn),
//	    gormx.WithConnectionPool(100, 10, time.Hour), // maxOpen 在前（#76）
//	)
//
// 需要 OTel 追踪时（装饰器显式接入，无 SDK 时 noop）：
//
//	db, err := gormx.Open(mysql.Open(dsn))
//	if err := db.Use(gormotel.NewPlugin()); err != nil { ... }
func Open(dialector gorm.Dialector, opts ...OpenOption) (*gorm.DB, error) {
	return openWithConfig(dialector, parseOpenOptions(opts...))
}
