package gormx

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"time"

	pkgerrors "github.com/oekit/pkg/errors"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/plugin/dbresolver"
)

// MySQLClusterConfig 是 MySQL 主从（一主多从，读分拆）连接配置，可直接从 YAML 反序列化。
//
// Master 为主库：写操作与事务恒走主库；Replicas 为从库组（至少 1 个）：读操作
// 经 dbresolver 默认 RandomPolicy 分拆到从库。单节点部署请用 OpenMySQL /
// OpenMySQLDSN（主从至少 1 个从库，空 Replicas 列表构造期 fail-fast）。
//
// 副本连接池不继承父库设置（dbresolver v1.6.2 实证）：dbresolver 对每个副本
// 以 *gorm.Config 浅拷贝独立 gorm.Open 新池，而 SetMaxOpenConns/SetMaxIdleConns/
// SetConnMaxLifetime 是 gorm.Open 之后打在父库 *sql.DB 上的 database/sql 层参数，
// 不会随拷贝传播；dbresolver 也未暴露副本池配置面。副本池实际使用
// gorm/database/sql 缺省（MaxOpenConns=0 无上限 / MaxIdleConns=2 /
// ConnMaxLifetime=0 永不过期）。
//
// ⚠️ Replicas[i] 的 MaxOpenConns / MaxIdleConns / ConnMaxLifeMin **不支持**：
// 此前这些字段被静默忽略（调用方以为生效、实际副本池仍是缺省），现在构造期
// fail-fast——任一 Replica 设置池字段即返回 error，点名 replica[i] 与不支持
// 的字段（不拨号）。请移除这些字段，或在下层驱动层配置副本池。主库池默认与
// OpenMySQL 一致（100 / 10 / 30m，或 Master 的显式池值），调用方 opts 后写者
// 生效。
//
// 事务语义（dbresolver）：Transaction/Begin 在父库（= 主库）上开事务，事务内
// 所有语句不再切换路由，恒走主库。需要手工切换路由时用
// db.Clauses(dbresolver.Write) / db.Clauses(dbresolver.Read)。
type MySQLClusterConfig struct {
	Master   MySQLConfig   `yaml:"master"`
	Replicas []MySQLConfig `yaml:"replicas"`
}

// OpenMySQLCluster 从主从配置创建 GORM DB 实例（一主多从，读分拆）。与单节点
// 入口 OpenMySQL 同构，把构造期纪律（fail-fast 校验 + 逐节点探活 + 池默认）
// 复用到集群形态：
//
//   - 校验（拨号前 fail-fast）：Master 走 OpenMySQL 同款 host 空 / port
//     1..65535 校验；Replicas 空列表 fail-fast；每个 Replica 同款校验，错误
//     点名 replica[i]；
//   - 逐节点探活（默认开，WithSkipProbe 跳过）：Master + 每个 Replica 各自
//     独立 gorm.Open + Ping（10s 超时，与 OpenMySQL 同口径）；探测全部执行
//     （聚合所有失败节点的错误，不全止于首错）；任一失败回收已建连接，回收
//     错误与探测错误经 errors.Join 聚合上抛，错误点名节点（master / replica[i]）；
//   - 全绿后装配：gorm.Open(Master)（主库池默认 100/10/30m 或 Master 显式
//     池值，调用方 opts 后写者生效）+ Use(dbresolver.Register(Config{
//     Replicas: [...]}))；Sources 留空 —— dbresolver 对空 Sources 复用父
//     ConnPool（即池已配置的 Master 句柄），避免主库被隐式二次建池；
//   - Use 失败回收：Register/Use 返回错误时回收父连接池并 errors.Join 上抛。
//
// 注意：gorm.Open 自身自动 Ping 且 Ping 失败返回 error（dbresolver v1.6.2 对
// 每个副本也走 gorm.Open），即使 WithSkipProbe，副本连通性仍被 gorm 层兜底；
// WithSkipProbe 只跳过本入口追加的探测（与单节点口径一致），需要一并跳过
// gorm.Open 自动 Ping 时传
// WithGormOptions(&gorm.Config{DisableAutomaticPing: true})。
func OpenMySQLCluster(cfg MySQLClusterConfig, opts ...OpenOption) (*gorm.DB, error) {
	masterDSN, err := validateAndBuildMySQLDSN(cfg.Master)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "gormx: mysql cluster master")
	}
	if len(cfg.Replicas) == 0 {
		return nil, pkgerrors.New("gormx: mysql cluster requires at least one replica (use OpenMySQL for single-node)")
	}
	replicaDSNs := make([]string, 0, len(cfg.Replicas))
	for i, rc := range cfg.Replicas {
		dsn, rerr := validateAndBuildMySQLDSN(rc)
		if rerr != nil {
			return nil, pkgerrors.Wrapf(rerr, "gormx: mysql cluster replica[%d]", i)
		}
		if perr := validateReplicaPoolSettings(i, rc); perr != nil {
			return nil, perr
		}
		replicaDSNs = append(replicaDSNs, dsn)
	}

	// 主库池默认与 OpenMySQL 一致（#262/#375）：零值回退同一组常量；主库
	// 配置显式池值优先；调用方 opts 后写者生效。
	m := cfg.Master
	if m.MaxIdleConns <= 0 {
		m.MaxIdleConns = defaultMySQLMaxIdleConns
	}
	if m.MaxOpenConns <= 0 {
		m.MaxOpenConns = defaultMySQLMaxOpenConns
	}
	connMaxLife := time.Duration(m.ConnMaxLifeMin) * time.Minute
	if connMaxLife == 0 {
		connMaxLife = defaultMySQLConnMaxLifetime
	}
	opts = append([]OpenOption{WithConnectionPool(m.MaxOpenConns, m.MaxIdleConns, connMaxLife)}, opts...)

	return openMySQLCluster(masterDSN, replicaDSNs, parseOpenOptions(opts...))
}

// OpenMySQLClusterDSN 从完整 MySQL DSN 创建主从 GORM DB 实例（OpenMySQLCluster
// 的 DSN 变体，与 OpenMySQL / OpenMySQLDSN 双入口对称）。
//
// 校验、逐节点探活、池默认（100 / 10 / 30m）、dbresolver 装配与事务语义与
// OpenMySQLCluster 完全一致；masterDSN / replicaDSNs 逐条走 OpenMySQLDSN 同款
// parseMySQLDSN 校验（空 DSN、host 缺失、port 越界拨号前拒绝），错误点名节点。
func OpenMySQLClusterDSN(masterDSN string, replicaDSNs []string, opts ...OpenOption) (*gorm.DB, error) {
	mc, err := parseMySQLDSN(masterDSN)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "gormx: mysql cluster master")
	}
	if len(replicaDSNs) == 0 {
		return nil, pkgerrors.New("gormx: mysql cluster requires at least one replica (use OpenMySQLDSN for single-node)")
	}
	normalized := make([]string, 0, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		rc, rerr := parseMySQLDSN(dsn)
		if rerr != nil {
			return nil, pkgerrors.Wrapf(rerr, "gormx: mysql cluster replica[%d]", i)
		}
		normalized = append(normalized, rc.FormatDSN())
	}
	opts = append([]OpenOption{WithConnectionPool(defaultMySQLMaxOpenConns, defaultMySQLMaxIdleConns, defaultMySQLConnMaxLifetime)}, opts...)
	return openMySQLCluster(mc.FormatDSN(), normalized, parseOpenOptions(opts...))
}

// validateAndBuildMySQLDSN 复用 OpenMySQL 的构造期校验（host 空 / port 区间）
// 并组装 DSN。
func validateAndBuildMySQLDSN(cfg MySQLConfig) (string, error) {
	if cfg.Host == "" {
		return "", pkgerrors.New("gormx: mysql host is empty (config key host)——漏配 host 不是「改连本机」的暗号而是配置缺口（\":3306\" 经 Go dial 解析为回环），本机恰有 MySQL 时构造成功、数据写进错误实例且零日志")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return "", pkgerrors.Newf("gormx: mysql port %d out of range 1..65535 (config key port)", cfg.Port)
	}
	return buildMySQLDSN(cfg)
}

// validateReplicaPoolSettings 拒绝 Replicas[i] 上被 dbresolver 静默忽略的
// 池字段（#deep-1222）：正数/非零池设置曾被构造期接受但永不生效，调用方
// 以为副本池已限流、实际仍是无上限缺省。错误点名 replica[i] 与字段。
func validateReplicaPoolSettings(i int, rc MySQLConfig) error {
	var fields []string
	if rc.MaxOpenConns > 0 {
		fields = append(fields, "max_open_conns (MaxOpenConns)")
	}
	if rc.MaxIdleConns > 0 {
		fields = append(fields, "max_idle_conns (MaxIdleConns)")
	}
	if rc.ConnMaxLifeMin != 0 {
		fields = append(fields, "conn_max_life_min (ConnMaxLifeMin)")
	}
	if len(fields) == 0 {
		return nil
	}
	return pkgerrors.Newf("gormx: mysql cluster replica[%d] sets unsupported pool field(s): %s (dbresolver does not propagate per-replica pool settings; replica pool uses database/sql defaults—remove these fields or configure replica pooling at the driver layer)", i, strings.Join(fields, ", "))
}

// openMySQLCluster 统一的集群构造路径：选项已由入口解析一次，cfg 在多节点
// 探活与最终装配间复用（不重复应用 OpenOption 副作用）；逐节点探活（除非
// cfg.SkipProbe）→ 全绿后装配 dbresolver。
func openMySQLCluster(masterDSN string, replicaDSNs []string, cfg *openConfig) (*gorm.DB, error) {
	if !cfg.SkipProbe {
		nodes := make([]probeTarget, 0, 1+len(replicaDSNs))
		nodes = append(nodes, probeTarget{name: "master", dialector: gormmysql.Open(masterDSN)})
		for i, dsn := range replicaDSNs {
			nodes = append(nodes, probeTarget{
				name:      "replica[" + strconv.Itoa(i) + "]",
				dialector: gormmysql.Open(dsn),
			})
		}
		if err := probeClusterNodes("mysql", nodes, cfg); err != nil {
			return nil, err
		}
	}
	replicas := make([]gorm.Dialector, len(replicaDSNs))
	for i, dsn := range replicaDSNs {
		replicas[i] = gormmysql.Open(dsn)
	}
	return assembleCluster(gormmysql.Open(masterDSN), replicas, cfg)
}

type probeTarget struct {
	name      string
	dialector gorm.Dialector
}

// probeClusterNodes 逐节点独立 gorm.Open + Ping（10s 超时），探测全部执行
// 并聚合所有失败节点的错误；成功节点的探测连接随即关闭（装配阶段会重新打开）。
func probeClusterNodes(vendor string, nodes []probeTarget, cfg *openConfig) error {
	var errs []error
	for _, n := range nodes {
		if err := probeClusterNode(vendor, n, cfg); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func probeClusterNode(vendor string, n probeTarget, cfg *openConfig) error {
	db, err := openWithConfig(n.dialector, cfg)
	if err != nil {
		return pkgerrors.Wrapf(err, "%s cluster %s probe failed", vendor, n.name)
	}
	sqlDB, err := db.DB()
	if err != nil {
		return pkgerrors.Wrapf(err, "%s cluster %s probe db handle failed", vendor, n.name)
	}
	pctx, cancel := context.WithTimeout(context.Background(), probeTimeout)
	defer cancel()
	perr := sqlDB.PingContext(pctx)
	cerr := sqlDB.Close()
	switch {
	case perr != nil && cerr != nil:
		return errors.Join(
			pkgerrors.Wrapf(perr, "%s cluster %s ping failed", vendor, n.name),
			pkgerrors.Wrapf(cerr, "%s cluster %s close failed", vendor, n.name),
		)
	case perr != nil:
		return pkgerrors.Wrapf(perr, "%s cluster %s ping failed", vendor, n.name)
	case cerr != nil:
		return pkgerrors.Wrapf(cerr, "%s cluster %s close failed", vendor, n.name)
	}
	return nil
}

// assembleCluster 全绿后装配：开主库（复用其连接池为 Sources）+ 挂 dbresolver
// （Sources 留空复用父 ConnPool，Replicas 为从库 dialector 组）。
func assembleCluster(master gorm.Dialector, replicas []gorm.Dialector, cfg *openConfig) (*gorm.DB, error) {
	db, err := openWithConfig(master, cfg)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "gormx: open cluster master failed")
	}
	if err := db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicas})); err != nil {
		errs := []error{pkgerrors.Wrapf(err, "gormx: register dbresolver failed")}
		if sqlDB, derr := db.DB(); derr != nil {
			errs = append(errs, pkgerrors.Wrapf(derr, "gormx: cluster master db handle failed"))
		} else if cerr := sqlDB.Close(); cerr != nil {
			errs = append(errs, pkgerrors.Wrapf(cerr, "gormx: cluster master close failed"))
		}
		return nil, errors.Join(errs...)
	}
	return db, nil
}
