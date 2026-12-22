package postgresdrv

import (
	"context"
	"errors"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/internal/openconfig"
	pkgerrors "github.com/oekit/pkg/errors"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormLogger "gorm.io/gorm/logger"
)

// probeTimeout 构造期连通性验证的超时（#374）：探测类 ≤10s（AGENTS.md
// 超时纪律），与 gormx.OpenMySQL 的 probeTimeout 同口径。
const probeTimeout = 10 * time.Second

// 连接池默认值（#374）：与 gormx.OpenMySQL 的默认值一致（maxOpen 在前）。
// OpenOption 次序 = 后写者生效：调用方在 opts 里传 WithConnectionPool 可覆盖。
const (
	defaultMaxOpenConns    = 100
	defaultMaxIdleConns    = 10
	defaultConnMaxLifetime = 30 * time.Minute
)

// Open 从 PostgreSQL DSN 创建 GORM DB 实例（#374）。
//
// 构造期护栏：
//   - DSN 为空、未显式给出 host、port 不在 1..65535 ⇒ 构造期 fail-fast，
//     不发起任何拨号（「postgres:///db」经 pgx 会套默认本机 socket，本入口
//     显式拒绝，避免漏配 host 静默连本机）；
//   - DSN 语法最终由 pgx 解析（与驱动同源），本入口只做 host/port 的构造期
//     护栏校验；
//   - 打开后 Ping 验证连通性：失败回收连接池（Close），回收错误与 Ping 错误
//     经 errors.Join 聚合上抛。测试 / 离线场景可用 gormx.WithSkipProbe 跳过
//     该验证（gorm.Open 自身的自动 Ping 行为不变）。
//
// 连接池默认 MaxOpenConns=100 / MaxIdleConns=10 / ConnMaxLifetime=30m，与
// gormx.OpenMySQL 一致；显式传 gormx.WithConnectionPool 可覆盖。日志与其余
// gormx.OpenOption 原样透传。
func Open(dsn string, opts ...gormx.OpenOption) (*gorm.DB, error) {
	if err := validateDSN(dsn); err != nil {
		return nil, err
	}

	// 池默认值在前、调用方 opts 在后（与 OpenMySQL 同口径）：显式传入的
	// WithConnectionPool 覆盖默认池配置。
	opts = append([]gormx.OpenOption{
		gormx.WithConnectionPool(defaultMaxOpenConns, defaultMaxIdleConns, defaultConnMaxLifetime),
	}, opts...)

	cfg := parseOpenOptions(opts...)
	db, err := openWithConfig(postgres.Open(dsn), cfg)
	if err != nil {
		return nil, err
	}
	if cfg.SkipProbe {
		return db, nil
	}
	if err := probeConn(db); err != nil {
		return nil, err
	}
	return db, nil
}

// parseOpenOptions 把 gormx.OpenOption 序列一次性解析为内部配置快照
// （openConfig 是 openconfig.Config 的别名，底层函数类型一致，仅做转换）。
// 入口只解析一次，逐节点探活与最终装配复用同一快照，避免 OpenOption
// 副作用重复执行（#deep-1222）。
func parseOpenOptions(opts ...gormx.OpenOption) *openconfig.Config {
	converted := make([]openconfig.ConfigOption, len(opts))
	for i, opt := range opts {
		converted[i] = openconfig.ConfigOption(opt)
	}
	return openconfig.Parse(converted...)
}

// openWithConfig 用已解析配置打开连接（不重新应用 opts）。
func openWithConfig(dialector gorm.Dialector, cfg *openconfig.Config) (*gorm.DB, error) {
	return openconfig.Open(dialector, cfg, func() gormLogger.Interface { return gormx.NewDefaultLogger() })
}

// probeConn 构造期连通性验证（对齐 gormx.probeConn / redisx#149）：Ping 失败
// 时回收已创建的连接池（连接可能已拨号），回收失败与 Ping 失败经 errors.Join
// 聚合上抛——两侧各自 %w 包装，errors.Is/As 判定口径不变。
func probeConn(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	pctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	if perr := sqlDB.PingContext(pctx); perr != nil {
		cerr := sqlDB.Close()
		if cerr != nil {
			return errors.Join(
				pkgerrors.Wrapf(perr, "postgresdrv: postgres ping failed"),
				pkgerrors.Wrapf(cerr, "postgresdrv: postgres close failed"),
			)
		}
		return pkgerrors.Wrapf(perr, "postgresdrv: postgres ping failed")
	}
	return nil
}
