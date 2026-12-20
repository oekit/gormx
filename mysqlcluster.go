package gormx

import (
	"errors"
	"strconv"

	pkgerrors "github.com/oekit/pkg/errors"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// MySQLClusterConfig 是 MySQL 主从集群连接配置（一主多从，读分拆），可直接
// 从 YAML 反序列化。单节点形态请用 [OpenMySQL] / [OpenMySQLDSN]。
type MySQLClusterConfig struct {
	Master   MySQLConfig   `yaml:"master"`
	Replicas []MySQLConfig `yaml:"replicas"`
}

// OpenMySQLCluster 从主从配置创建带读写分拆的 GORM DB 实例（#383）。
//
// 底层挂 GORM 官方 dbresolver 插件：master 经 [OpenMySQL] 同款路径打开并
// 作为 Sources（dbresolver 对空 Sources 复用父 ConnPool，即池已配置的
// master 句柄，master 不被二次建池），Replicas 逐个建池；读流量在从库组
// 间按 RandomPolicy 分摊（可用 gormx.Open 后另行 Use 定制 Policy，或改用
// Clauses(dbresolver.Write/Read) 逐查询强制）。
//
// 读写路由语义（dbresolver v1.6.2 callbacks.go 实证，与 godoc 同步）：
//   - Create/Update/Delete ⇒ Sources（写）；
//   - Query/Row ⇒ Replicas（读），除非 Clauses(dbresolver.Write) 强制写、
//     或带 FOR 锁子句（clause.Locking，如 FOR UPDATE）⇒ Sources；
//   - Raw/Exec 按 SQL 前缀猜测：去空白后以 select 开头（大小写不敏感）且
//     结尾非 "for update" ⇒ Replicas，其余 ⇒ Sources；
//   - **事务恒走 Sources**：Transaction/Begin 在 master 上开事务，事务内
//     所有语句不再切换——写后同事务读不经过从库，不存在「写完读不到」。
//
// ⚠️ 副本连接池**不继承** master 的池设置（dbresolver 的 convertToConnPool
// 只浅拷贝 gorm.Config，database/sql 层的 SetMaxOpenConns 等参数不随之传
// 播）：各副本池为 database/sql 缺省（MaxOpenConns=0 无上限、MaxIdleConns=2、
// ConnMaxLifetime 永不过期）。WithConnectionPool 只作用于 master；需要收紧
// 副本池时目前须自行 db.Use 挂 dbresolver 并对副本 ConnPool 显式 Set。
//
// 构造期护栏（全继承既有口径）：
//   - 校验：master 全字段校验（与 [OpenMySQL] 同款 host/port fail-fast）；
//     Replicas 空列表 fail-fast（主从至少 1 从库，单节点请用既有入口）；
//     逐副本同款校验——全部在拨号前完成；
//   - 探活：master + 每个 replica 逐节点独立 gorm.Open+Ping（10s 超时，
//     OpenMySQL 单节点同款）；全部节点探测完才装配（聚合所有失败节点的错误，
//     不止于首错），任一失败回收已建连接并 errors.Join 聚合上抛（#149 口
//     径），错误点名节点（master / replica[i]）；[WithSkipProbe] 跳过。
//     注意跳过的只是本入口追加的验证，gorm.Open 自身的自动 Ping 行为不变
//     （dbresolver 装配时也会对每个副本 gorm.Open 自动 Ping，不可达副本
//     使 Use 失败——需要彻底跳过时传
//     WithGormOptions(&gorm.Config{DisableAutomaticPing: true})）；
//   - master 池默认 100/10/30m（cfg.Master 显式池值优先，调用方 opts 后写
//     者生效，#76：maxOpen 在前）；Use 挂 dbresolver 失败时回收 master
//     连接池并聚合上抛。
//
// 用法：
//
//	db, err := gormx.OpenMySQLCluster(gormx.MySQLClusterConfig{
//	    Master: gormx.MySQLConfig{Host: "db1...", Port: 3306, ...},
//	    Replicas: []gormx.MySQLConfig{
//	        {Host: "db2...", Port: 3306, ...},
//	        {Host: "db3...", Port: 3306, ...},
//	    },
//	})
func OpenMySQLCluster(cfg MySQLClusterConfig, opts ...OpenOption) (*gorm.DB, error) {
	// 构造期校验（#262/#383）：master + 逐副本，全部在拨号前 fail-fast。
	if err := validateMySQLConfig(cfg.Master); err != nil {
		return nil, err
	}
	if len(cfg.Replicas) == 0 {
		return nil, pkgerrors.New("gormx: mysql cluster replicas is empty——主从至少 1 从库，单节点请用 OpenMySQL / OpenMySQLDSN")
	}
	for i := range cfg.Replicas {
		if err := validateMySQLConfig(cfg.Replicas[i]); err != nil {
			return nil, pkgerrors.Wrapf(err, "gormx: mysql cluster replica[%d]", i)
		}
	}

	masterDSN, err := buildMySQLDSN(cfg.Master)
	if err != nil {
		return nil, err
	}
	replicaDSNs := make([]string, len(cfg.Replicas))
	for i := range cfg.Replicas {
		dsn, err := buildMySQLDSN(cfg.Replicas[i])
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "gormx: mysql cluster replica[%d] build dsn", i)
		}
		replicaDSNs[i] = dsn
	}

	return openMySQLCluster(masterDSN, replicaDSNs, mysqlPoolOption(cfg.Master), opts...)
}

// OpenMySQLClusterDSN 从主从完整 DSN 创建带读写分拆的 GORM DB 实例（#383，
// 与 [OpenMySQLDSN] 之于 [OpenMySQL] 的关系同构），适用于迁移工具等只拿到
// 历史 DSN（user:pass@tcp(host:port)/db?...）的配置。
//
// 校验口径与 OpenMySQLDSN 一致（#375）：master/逐副本 DSN 为空、解析失败、
// tcp 协议下 host 空 / port 不在 1..65535 都在拨号前 fail-fast（副本错误
// 点名 replica[i]）；DSN 经 go-sql-driver ParseDSN → FormatDSN 规范化后再
// 交给驱动。探活、池默认、路由语义、副本池边界与 [OpenMySQLCluster] 完全
// 同口径（master 池默认 100/10/30m，副本池为 database/sql 缺省——见
// OpenMySQLCluster godoc）。
//
// 用法：
//
//	db, err := gormx.OpenMySQLClusterDSN(cfg.Database.MasterDSN,
//	    []string{cfg.Database.ReplicaDSN1, cfg.Database.ReplicaDSN2})
func OpenMySQLClusterDSN(masterDSN string, replicaDSNs []string, opts ...OpenOption) (*gorm.DB, error) {
	if len(replicaDSNs) == 0 {
		return nil, pkgerrors.New("gormx: mysql cluster replicas is empty——主从至少 1 从库，单节点请用 OpenMySQLDSN")
	}
	mcfg, err := parseMySQLDSN(masterDSN)
	if err != nil {
		return nil, err
	}
	replicas := make([]string, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		rcfg, err := parseMySQLDSN(dsn)
		if err != nil {
			return nil, pkgerrors.Wrapf(err, "gormx: mysql cluster replica[%d]", i)
		}
		replicas[i] = rcfg.FormatDSN()
	}

	return openMySQLCluster(mcfg.FormatDSN(), replicas, mysqlPoolOption(MySQLConfig{}), opts...)
}

// openMySQLCluster 统一主从装配路径（#383）：逐节点探活（除非 WithSkipProbe）
// → gorm.Open(master)（池默认/opts 照常）→ Use(dbresolver.Register(Replicas))。
// Sources 留空：dbresolver 对空 Sources 复用父 ConnPool，master 句柄不被
// 二次建池（池配置保持在 master 上生效）。
func openMySQLCluster(masterDSN string, replicaDSNs []string, masterPool OpenOption, opts ...OpenOption) (*gorm.DB, error) {
	if !HasSkipProbe(opts...) {
		if err := probeMySQLClusterNodes(masterDSN, replicaDSNs, opts); err != nil {
			return nil, err
		}
	}

	db, err := openMySQL(masterDSN, append([]OpenOption{masterPool}, opts...)...)
	if err != nil {
		return nil, err
	}

	replicas := make([]gorm.Dialector, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		replicas[i] = gormmysql.Open(dsn)
	}
	if uerr := db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas})); uerr != nil {
		// Use 失败（如某副本 gorm.Open 自动 Ping 不可达）：回收 master
		// 连接池（已拨号），回收错误与装配错误 errors.Join 聚合上抛（#149）。
		cerr := closeClusterDB(db)
		if cerr != nil {
			return nil, errors.Join(
				pkgerrors.Wrapf(uerr, "gormx: mysql cluster attach dbresolver"),
				pkgerrors.Wrapf(cerr, "gormx: mysql cluster close failed"),
			)
		}
		return nil, pkgerrors.Wrapf(uerr, "gormx: mysql cluster attach dbresolver")
	}
	return db, nil
}

// probeMySQLClusterNodes 逐节点探活（#383，对齐 #262/#149）：master +
// 每个 replica 各自独立 gorm.Open+Ping（10s 超时）；全部节点探测完才返回
// （聚合所有失败而非止于首错，一次报全拓扑缺口）；已建连接全部回收，回收
// 错误与探测错误 errors.Join 聚合上抛，错误点名节点（master / replica[i]）。
func probeMySQLClusterNodes(masterDSN string, replicaDSNs []string, opts []OpenOption) error {
	dsns := append([]string{masterDSN}, replicaDSNs...)
	labels := make([]string, len(dsns))
	labels[0] = "master"
	for i := range replicaDSNs {
		labels[i+1] = "replica[" + strconv.Itoa(i) + "]"
	}

	// 探测连接独立建池、用完即收：WithSkipProbe 前置跳过 openMySQL 内部的
	// 探活（本函数自己显式 probeConn），其余 opts（池/日志等）原样透传。
	probeOpts := append([]OpenOption{WithSkipProbe()}, opts...)
	var errs []error
	for i, dsn := range dsns {
		db, err := openMySQL(dsn, probeOpts...)
		if err != nil {
			errs = append(errs, pkgerrors.Wrapf(err, "gormx: mysql cluster node %s open failed", labels[i]))
			continue
		}
		if err := probeConn(db); err != nil {
			errs = append(errs, pkgerrors.Wrapf(err, "gormx: mysql cluster node %s probe failed", labels[i]))
			continue
		}
		if cerr := closeClusterDB(db); cerr != nil {
			errs = append(errs, pkgerrors.Wrapf(cerr, "gormx: mysql cluster node %s close failed", labels[i]))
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
