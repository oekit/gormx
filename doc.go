// Package gormx 提供 GORM 数据库客户端封装。
//
// 统一封装：自定义 Logger、连接池配置、会话级咨询锁（RunWithAdvisoryLock：拿锁→执行→解锁钉在同一条连接上，#79）。
// 零可观测性副作用：构造不注入任何 tracing 插件。
//
// # 快速接入
//
// 基本用法：
//
//	db, err := gorm.Open(mysql.Open(dsn))
//	if err != nil {
//	    log.Fatal(err)
//	}
//
// 自定义连接池：
//
//	db, err := gorm.OpenWithPool(mysql.Open(dsn),
//	    10,              // maxIdleConns
//	    100,             // maxOpenConns
//	    30*time.Minute,  // connMaxLifetime
//	)
//
// # OTel 追踪（装饰器显式接入）
//
// 本包不做任何 tracing 注入。需要 SQL Span 时
// 用 github.com/oekit/tracing/gormotel 显式挂载（无 SDK 时 noop）：
//
//	db, err := gormx.Open(mysql.Open(dsn))
//	if err := db.Use(gormotel.NewPlugin(gormotel.WithDBName("mydb"))); err != nil {
//	    return err
//	}
//
// # 自定义 Logger
//
// 默认使用内置 Logger，支持：
//   - 慢查询阈值：默认 200ms
//   - 日志级别：默认 Warn（只记慢查询与错误 SQL；Info 级全量 SQL 含完整
//     绑定值，需显式 LogMode(logger.Info) 打开并建议配合 WithRedactColumns 脱敏）
//
// # 整型软删与业务唯一键共存（gormx#346）
//
// [IntSoftDelete] 将 DELETE 改写为 UPDATE deleted = 1，软删行仍物理存在并占用
// 普通 UNIQUE 索引，导致「删后重建同唯一键」触发唯一约束冲突。PostgreSQL /
// SQLite 请使用部分唯一索引（可经 [UniqueAliveIndexSQL] 生成 DDL），MySQL 请使用
// 虚拟生成列 + 普通唯一索引或时间戳软删联合唯一键——详见 [IntSoftDelete] 文档。
// 生命周期: Stable
package gormx
