package postgresdrv

import (
	"errors"
	"strconv"

	"github.com/oekit/gormx"
	pkgerrors "github.com/oekit/pkg/errors"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// OpenCluster 从主从 DSN 创建带读写分拆的 GORM DB 实例（#383，一主多从，
// 与 gormx.OpenMySQLCluster 同口径；单节点形态请用 Open）。
//
// 底层挂 GORM 官方 dbresolver 插件：master 经 Open 同款路径打开并作为
// Sources（dbresolver 对空 Sources 复用父 ConnPool，master 不被二次建池），
// Replicas 逐个建池；读流量在从库组间按 RandomPolicy 分摊（可用
// gormx.Open 后另行 Use 定制 Policy，或 Clauses(dbresolver.Write/Read)
// 逐查询强制）。
//
// 读写路由语义（dbresolver v1.6.2 callbacks.go 实证）：
//   - Create/Update/Delete ⇒ Sources（写）；
//   - Query/Row ⇒ Replicas（读），除非 Clauses(dbresolver.Write) 强制写、
//     或带 FOR 锁子句（clause.Locking，如 FOR UPDATE）⇒ Sources；
//   - Raw/Exec 按 SQL 前缀猜测：去空白后以 select 开头（大小写不敏感）且
//     结尾非 "for update" ⇒ Replicas，其余 ⇒ Sources；
//   - **事务恒走 Sources**：Transaction/Begin 在 master 上开事务，事务内
//     所有语句不再切换——写后同事务读不经过从库。
//
// ⚠️ 副本连接池**不继承** master 的池设置（dbresolver 的 convertToConnPool
// 只浅拷贝 gorm.Config，database/sql 层的 SetMaxOpenConns 等参数不随之传
// 播）：各副本池为 database/sql 缺省（MaxOpenConns=0 无上限、MaxIdleConns=2、
// ConnMaxLifetime 永不过期）。gormx.WithConnectionPool 只作用于 master。
//
// 构造期护栏（全继承既有口径）：
//   - 校验（拨号前 fail-fast）：masterDSN 走 Open 同款 DSN 校验（空 / 未
//     显式给 host / port 非法）；replicaDSNs 空列表 fail-fast（主从至少
//     1 从库，单节点请用 Open）；逐副本同款校验，错误点名 replica[i]；
//   - 探活：master + 每个 replica 逐节点独立 gorm.Open+Ping（10s 超时）；
//     全部节点探测完才装配（聚合所有失败节点的错误，不止于首错），任一
//     失败回收已建连接并 errors.Join 聚合上抛（#149 口径）；gormx.WithSkipProbe
//     跳过——跳过的只是本入口追加的验证，gorm.Open 自身的自动 Ping 行为
//     不变（dbresolver 装配时对每个副本也会自动 Ping，需要彻底跳过时传
//     gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true})）；
//   - master 池默认 MaxOpen=100 / MaxIdle=10 / ConnMaxLifetime=30m（与 Open
//     一致，gormx.WithConnectionPool 可覆盖）；Use 挂 dbresolver 失败时
//     回收 master 连接池并聚合上抛。
//
// 用法：
//
//	db, err := postgresdrv.OpenCluster(
//	    "host=db1 port=5432 user=app password=pw dbname=shop sslmode=disable",
//	    []string{
//	        "host=db2 port=5432 user=app password=pw dbname=shop sslmode=disable",
//	        "host=db3 port=5432 user=app password=pw dbname=shop sslmode=disable",
//	    },
//	    gormx.WithConnectionPool(100, 10, time.Hour),
//	)
func OpenCluster(masterDSN string, replicaDSNs []string, opts ...gormx.OpenOption) (*gorm.DB, error) {
	// 构造期校验（#374/#383）：master + 逐副本，全部在拨号前 fail-fast。
	if len(replicaDSNs) == 0 {
		return nil, pkgerrors.New("postgresdrv: postgres cluster replicas is empty——主从至少 1 从库，单节点请用 postgresdrv.Open")
	}
	if err := validateDSN(masterDSN); err != nil {
		return nil, err
	}
	for i, dsn := range replicaDSNs {
		if err := validateDSN(dsn); err != nil {
			return nil, pkgerrors.Wrapf(err, "postgresdrv: postgres cluster replica[%d]", i)
		}
	}

	if !gormx.HasSkipProbe(opts...) {
		if err := probeClusterNodes(masterDSN, replicaDSNs, opts); err != nil {
			return nil, err
		}
	}

	db, err := Open(masterDSN, opts...)
	if err != nil {
		return nil, err
	}

	replicas := make([]gorm.Dialector, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		replicas[i] = postgres.Open(dsn)
	}
	if uerr := db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas})); uerr != nil {
		// Use 失败（如某副本 gorm.Open 自动 Ping 不可达）：回收 master
		// 连接池（已拨号），回收错误与装配错误 errors.Join 聚合上抛（#149）。
		cerr := closeClusterDB(db)
		if cerr != nil {
			return nil, errors.Join(
				pkgerrors.Wrapf(uerr, "postgresdrv: postgres cluster attach dbresolver"),
				pkgerrors.Wrapf(cerr, "postgresdrv: postgres cluster close failed"),
			)
		}
		return nil, pkgerrors.Wrapf(uerr, "postgresdrv: postgres cluster attach dbresolver")
	}
	return db, nil
}

// probeClusterNodes 逐节点探活（#383，对齐 gormx.OpenMySQLCluster 同款）：
// master + 每个 replica 各自独立 gorm.Open+Ping（10s 超时）；全部节点探测完
// 才返回（聚合所有失败而非止于首错）；已建连接全部回收，回收错误与探测错误
// errors.Join 聚合上抛，错误点名节点（master / replica[i]）。
func probeClusterNodes(masterDSN string, replicaDSNs []string, opts []gormx.OpenOption) error {
	dsns := append([]string{masterDSN}, replicaDSNs...)
	labels := make([]string, len(dsns))
	labels[0] = "master"
	for i := range replicaDSNs {
		labels[i+1] = "replica[" + strconv.Itoa(i) + "]"
	}

	// 探测连接独立建池、用完即收：WithSkipProbe 前置跳过 Open 内部的探活
	// （本函数自己显式 probeConn），其余 opts 原样透传。
	probeOpts := append([]gormx.OpenOption{gormx.WithSkipProbe()}, opts...)
	var errs []error
	for i, dsn := range dsns {
		db, err := Open(dsn, probeOpts...)
		if err != nil {
			errs = append(errs, pkgerrors.Wrapf(err, "postgresdrv: postgres cluster node %s open failed", labels[i]))
			continue
		}
		if err := probeConn(db); err != nil {
			errs = append(errs, pkgerrors.Wrapf(err, "postgresdrv: postgres cluster node %s probe failed", labels[i]))
			continue
		}
		if cerr := closeClusterDB(db); cerr != nil {
			errs = append(errs, pkgerrors.Wrapf(cerr, "postgresdrv: postgres cluster node %s close failed", labels[i]))
		}
	}
	return errors.Join(errs...)
}

// closeClusterDB 回收 *gorm.DB 底层连接池（探测连接与 Use 失败回收共用）。
func closeClusterDB(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}
