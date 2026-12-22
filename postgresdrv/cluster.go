package postgresdrv

import (
	"context"
	"errors"
	"fmt"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/internal/openconfig"
	pkgerrors "github.com/oekit/pkg/errors"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// OpenCluster 从 PostgreSQL 主从 DSN 创建 GORM DB 实例（一主多从，读分拆），
// 与根包 OpenMySQLCluster / OpenMySQLClusterDSN 同构。
//
// 构造期纪律：
//   - 校验（拨号前 fail-fast）：masterDSN 走 Open 同款 validateDSN（空 DSN /
//     未显式给 host / port 不在 1..65535 拒绝）；replicaDSNs 空列表 fail-fast；
//     每个副本同款校验，错误点名 replica[i]；
//   - 逐节点探活（默认开，gormx.WithSkipProbe 跳过）：Master + 每个 Replica
//     各自独立 gorm.Open + Ping（10s 超时）；探测全部执行（聚合所有失败节点的
//     错误，不全止于首错），任一失败经 errors.Join 聚合上抛并点名节点
//     （master / replica[i]）；
//   - 装配：gormx.Open(masterDSN)（主库池默认 100/10/30m，调用方 opts 后写者
//     生效）+ Use(dbresolver.Register(Config{Replicas: [...]}))；Sources 留空
//     复用父 ConnPool（避免主库二次建池）；Use 失败回收父连接池并 errors.Join；
//   - 事务语义（dbresolver）：Transaction/Begin 恒走主库；手工切换路由用
//     db.Clauses(dbresolver.Write) / db.Clauses(dbresolver.Read)。
//
// 副本连接池不继承父库池设置（dbresolver v1.6.2 实证，详见
// gormx.MySQLClusterConfig 文档）：副本池为 database/sql 缺省。本入口只接受
// DSN，不暴露副本池字段（不存在 MySQL 配置侧那种「字段被静默忽略」面）。
// gorm.Open 自动 Ping 且失败返回 error（dbresolver 对每个副本同样 gorm.Open），
// WithSkipProbe 只跳过本入口追加的探测。选项只解析一次，逐节点探活与最终
// 装配复用同一配置快照（#deep-1222）。
func OpenCluster(masterDSN string, replicaDSNs []string, opts ...gormx.OpenOption) (*gorm.DB, error) {
	if err := validateDSN(masterDSN); err != nil {
		return nil, pkgerrors.Wrapf(err, "postgresdrv: cluster master")
	}
	if len(replicaDSNs) == 0 {
		return nil, pkgerrors.New("postgresdrv: postgres cluster requires at least one replica (use Open for single-node)")
	}
	for i, dsn := range replicaDSNs {
		if err := validateDSN(dsn); err != nil {
			return nil, pkgerrors.Wrapf(err, "postgresdrv: cluster replica[%d]", i)
		}
	}

	opts = append([]gormx.OpenOption{
		gormx.WithConnectionPool(defaultMaxOpenConns, defaultMaxIdleConns, defaultConnMaxLifetime),
	}, opts...)

	cfg := parseOpenOptions(opts...)
	if !cfg.SkipProbe {
		targets := make([]probeTarget, 0, 1+len(replicaDSNs))
		targets = append(targets, probeTarget{name: "master", dsn: masterDSN})
		for i, dsn := range replicaDSNs {
			targets = append(targets, probeTarget{name: fmt.Sprintf("replica[%d]", i), dsn: dsn})
		}
		var errs []error
		for _, t := range targets {
			if err := probeNode(t.name, t.dsn, cfg); err != nil {
				errs = append(errs, err)
			}
		}
		if err := errors.Join(errs...); err != nil {
			return nil, err
		}
	}

	db, err := openWithConfig(postgres.Open(masterDSN), cfg)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "postgresdrv: open cluster master failed")
	}
	replicas := make([]gorm.Dialector, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		replicas[i] = postgres.Open(dsn)
	}
	if err := db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas})); err != nil {
		errs := []error{pkgerrors.Wrapf(err, "postgresdrv: register dbresolver failed")}
		if sqlDB, derr := db.DB(); derr != nil {
			errs = append(errs, pkgerrors.Wrapf(derr, "postgresdrv: cluster master db handle failed"))
		} else if cerr := sqlDB.Close(); cerr != nil {
			errs = append(errs, pkgerrors.Wrapf(cerr, "postgresdrv: cluster master close failed"))
		}
		return nil, errors.Join(errs...)
	}
	return db, nil
}

type probeTarget struct {
	name string
	dsn  string
}

// probeNode 单节点独立 gorm.Open + Ping（10s 超时）；成功节点的探测连接随即关闭。
func probeNode(name, dsn string, cfg *openconfig.Config) error {
	db, err := openWithConfig(postgres.Open(dsn), cfg)
	if err != nil {
		return pkgerrors.Wrapf(err, "postgresdrv: cluster %s probe failed", name)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return pkgerrors.Wrapf(err, "postgresdrv: cluster %s probe db handle failed", name)
	}
	pctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	perr := sqlDB.PingContext(pctx)
	cerr := sqlDB.Close()
	switch {
	case perr != nil && cerr != nil:
		return errors.Join(
			pkgerrors.Wrapf(perr, "postgresdrv: cluster %s ping failed", name),
			pkgerrors.Wrapf(cerr, "postgresdrv: cluster %s close failed", name),
		)
	case perr != nil:
		return pkgerrors.Wrapf(perr, "postgresdrv: cluster %s ping failed", name)
	case cerr != nil:
		return pkgerrors.Wrapf(cerr, "postgresdrv: cluster %s close failed", name)
	}
	return nil
}
