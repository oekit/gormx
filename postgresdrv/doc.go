// Package postgresdrv 是 gormx 的 **opt-in PostgreSQL 驱动入口**（#374）。
//
// ## 为什么单独成包
//
// 与 sqlitedrv 同口径：根包 gormx 的生产代码不 import
// gorm.io/driver/postgres，PG 驱动（pgx 等）的依赖树只在显式 import 本子包的
// 二进制里出现。MySQL / PostgreSQL / SQLite 三个入口对称：
//
//	gormx.OpenMySQL(gormx.MySQLConfig{...})          // MySQL（拆分配置）
//	gormx.OpenMySQLDSN("user:pass@tcp(host:port)/db") // MySQL（完整 DSN）
//	postgresdrv.Open("host=... port=5432 dbname=...")  // PostgreSQL
//	sqlitedrv.Open("file:...")                          // SQLite（纯 Go 驱动）
//
// #383 起另有主从读分拆入口（与 gormx.OpenMySQLCluster 同口径，经
// gorm.io/plugin/dbresolver 挂载：写/事务恒走 master，SELECT 读从库组随机
// 分摊，逐节点探活聚合上抛，master 池默认与 Open 一致、副本池为
// database/sql 缺省不继承 master——详见 OpenCluster godoc）：
//
//	postgresdrv.OpenCluster(masterDSN, replicaDSNs, opts...)
//
// ## 契约
//
//   - 构造期 fail-fast：DSN 为空、DSN 未显式给出 host、port 不在 1..65535
//     在拨号前返回 error，不发起任何连接（OpenCluster 另拒绝空从库列表并
//     逐副本校验，错误点名 replica[i]）；
//   - 构造期 Ping（10s 超时）：失败回收连接池，回收错误与 Ping 错误经
//     errors.Join 聚合上抛；测试 / 离线场景可用 gormx.WithSkipProbe 跳过该
//     追加验证（gorm.Open 自身的自动 Ping 行为不变，需要一并跳过时传
//     gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true})；
//     OpenCluster 默认对 master 与每个 replica 逐节点探活，全部节点探测完
//     才装配并聚合所有失败节点错误）；
//   - 连接池默认与 gormx.OpenMySQL 一致：MaxOpenConns=100、MaxIdleConns=10、
//     ConnMaxLifetime=30m；显式传 gormx.WithConnectionPool 可覆盖（只作用
//     于 master）；
//   - 日志与其余 gormx.OpenOption 原样透传（如 gormx.WithLogger）。
//
// 用法：
//
//	db, err := postgresdrv.Open(
//	    "host=db.example.com port=5432 user=app password=pw dbname=shop sslmode=disable",
//	    gormx.WithConnectionPool(100, 10, time.Hour),
//	)
//
// 生命周期: Experimental
package postgresdrv
