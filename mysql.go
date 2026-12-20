package gormx

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"time"

	gomysql "github.com/go-sql-driver/mysql"
	pkgerrors "github.com/oekit/pkg/errors"
	gormmysql "gorm.io/driver/mysql"
	"gorm.io/gorm"
)

// MySQLConfig 是 MySQL 连接配置，可直接从 YAML 反序列化。
type MySQLConfig struct {
	Host           string `yaml:"host"`
	Port           int    `yaml:"port"`
	User           string `yaml:"user"`
	Password       string `yaml:"password"`
	DBName         string `yaml:"dbname"`
	MaxIdleConns   int    `yaml:"max_idle_conns"`
	MaxOpenConns   int    `yaml:"max_open_conns"`
	ConnMaxLifeMin int    `yaml:"conn_max_life_min"`
}

// probeTimeout 构造期连通性验证的超时（#262）：探测类 ≤10s（AGENTS.md
// 超时纪律）——Ping 卡死比失败更糟，必须把「构造期等死」圈在有界窗口内。
const probeTimeout = 10 * time.Second

// MySQL 连接池默认值（#262/#375）：OpenMySQL 的零值回退与 OpenMySQLDSN 的
// 默认配置共用同一组常量，两个入口的池默认口径必须一致。
const (
	defaultMySQLMaxOpenConns    = 100
	defaultMySQLMaxIdleConns    = 10
	defaultMySQLConnMaxLifetime = 30 * time.Minute
)

// OpenMySQL 从配置创建 GORM DB 实例（含连接池配置与构造期连通性验证；零
// tracing 注入，需要 SQL Span 经 github.com/oekit/tracing/gormotel 显式挂载）。
//
// 构造期护栏（#262，对齐 redisx config.go 的 redisx#217/#149 同族口径）：
//   - Host 为空、Port 不在 1..65535 构造期 fail-fast 返回 error，不发起
//     任何拨号——漏配 host 不是错误而是「改连本机」（":3306" 经 Go dial
//     解析为回环，redisx#217 同款事故面）：本机恰有 MySQL 时构造「成功」、
//     数据写进错误实例且零日志，gormx 对齐同口径显式报错拒绝；
//   - DSN 经 go-sql-driver 自家的 Config.FormatDSN 组装（Addr 用
//     net.JoinHostPort：Host 为 IPv6 字面量（如 "::1"）时正确括号化为
//     "[::1]:3306"——裸 "%s:%d" 会拼出 "tcp(::1:3306)"，驱动兜进
//     ensureHavePort 后成了 "[::1:3306]:3306" 双层括号错位地址，错误停在
//     dial 期且不点名 host）；密码/用户/库名交由驱动自身的往返契约
//     （FormatDSN→ParseDSN），不再手工拼接；
//   - 打开后立即 Ping 验证连通性：失败回收连接池（Close），回收错误与
//     Ping 错误经 errors.Join 聚合上抛（redisx#149：连接已拨号而 Ping
//     失败是唯一能观测到连接回收失败的时机，不得静默丢弃）。测试 / 离线
//     场景可用 WithSkipProbe 跳过该验证。
//
// 用法：
//
//	db, err := gormx.OpenMySQL(gormx.MySQLConfig{
//	    Host: cfg.Database.Host, Port: cfg.Database.Port,
//	    User: cfg.Database.User, Password: cfg.Database.Password,
//	    DBName: cfg.Database.DBName,
//	    MaxIdleConns: 10, MaxOpenConns: 100,
//	})
func OpenMySQL(cfg MySQLConfig, opts ...OpenOption) (*gorm.DB, error) {
	// 构造期 fail-fast（#262）：配置缺口在拨号前拒绝（redisx#217 同族口径
	// ——「漏配 host 不是错误而是改连本机」，改连本机恰是事故面本身）。
	if err := validateMySQLConfig(cfg); err != nil {
		return nil, err
	}

	dsn, err := buildMySQLDSN(cfg)
	if err != nil {
		return nil, err
	}

	// 池默认值在前、调用方 opts 在后：显式传入的 OpenOption 可覆盖默认池
	// 配置（选项次序 = 后写者生效）。#76：maxOpen 在前。
	opts = append([]OpenOption{mysqlPoolOption(cfg)}, opts...)

	return openMySQL(dsn, opts...)
}

// validateMySQLConfig 构造期 fail-fast（#262）：Host 空 / Port 不在 1..65535
// 在拨号前拒绝（redisx#217 同族口径）。OpenMySQL 与 OpenMySQLCluster 的
// master/逐副本校验共用同一份口径（#383）。
func validateMySQLConfig(cfg MySQLConfig) error {
	if cfg.Host == "" {
		return pkgerrors.New("gormx: mysql host is empty (config key host)——漏配 host 不是「改连本机」的暗号而是配置缺口（\":3306\" 经 Go dial 解析为回环），本机恰有 MySQL 时构造成功、数据写进错误实例且零日志")
	}
	if cfg.Port < 1 || cfg.Port > 65535 {
		return pkgerrors.Newf("gormx: mysql port %d out of range 1..65535 (config key port)", cfg.Port)
	}
	return nil
}

// mysqlPoolOption 归一 MySQLConfig 的池零值（#262/#375：MaxIdle≤0→10、
// MaxOpen≤0→100、ConnMaxLifeMin=0→30m，显式负 lifetime = 真正不限制）并
// 返回池 OpenOption。OpenMySQL 与 OpenMySQLCluster 的 master 共用同一份
// 默认口径（#383）。
func mysqlPoolOption(cfg MySQLConfig) OpenOption {
	if cfg.MaxIdleConns <= 0 {
		cfg.MaxIdleConns = defaultMySQLMaxIdleConns
	}
	if cfg.MaxOpenConns <= 0 {
		cfg.MaxOpenConns = defaultMySQLMaxOpenConns
	}

	// ConnMaxLifetime 生产默认 30 分钟（防火墙/NAT 空闲连接被静默掐断后，
	// 不限期的长连接会引发 "invalid connection" 突发错误——周期重建是
	// database/sql 的标准实践）。显式传负值 = 真正不限制。
	connMaxLife := time.Duration(cfg.ConnMaxLifeMin) * time.Minute
	if connMaxLife == 0 {
		connMaxLife = defaultMySQLConnMaxLifetime
	}
	return WithConnectionPool(cfg.MaxOpenConns, cfg.MaxIdleConns, connMaxLife)
}

// OpenMySQLDSN 从完整 MySQL DSN 创建 GORM DB 实例（#375），适用于迁移工具等
// 只拿到历史 DSN（user:pass@tcp(host:port)/db?...）的配置。
//
// 与 OpenMySQL 同口径：构造期 fail-fast + Ping 探活 + 连接池默认值，日志与
// 其余 OpenOption 原样透传。
//
// 构造期护栏：
//   - DSN 为空 / 解析失败构造期返回 error；
//   - tcp 协议下 host 为空、port 不在 1..65535 拒绝——「user@/db」与
//     「tcp(:3306)/db」在驱动 normalize 后会静默变成 127.0.0.1:3306，正是
//     OpenMySQL 同款事故面（漏配 host 不是「改连本机」的暗号而是配置缺口）；
//   - DSN 经 go-sql-driver ParseDSN → FormatDSN 规范化后再交给驱动（密码/
//     用户/库名走驱动自身的往返契约，不手工拼接）；
//   - 打开后 Ping 验证连通性：失败回收连接池（Close），回收错误与 Ping 错误
//     经 errors.Join 聚合上抛；测试 / 离线场景可用 WithSkipProbe 跳过该验证。
//
// 连接池默认 MaxOpenConns=100 / MaxIdleConns=10 / ConnMaxLifetime=30m（与
// OpenMySQL 默认值一致）；需要其他池参数时显式传 WithConnectionPool 覆盖。
//
// 用法：
//
//	db, err := gormx.OpenMySQLDSN(cfg.Database.DSN)
func OpenMySQLDSN(dsn string, opts ...OpenOption) (*gorm.DB, error) {
	cfg, err := parseMySQLDSN(dsn)
	if err != nil {
		return nil, err
	}

	// 池默认值在前、调用方 opts 在后：显式传入的 OpenOption 可覆盖默认池
	// 配置（选项次序 = 后写者生效）。#76：maxOpen 在前。
	opts = append([]OpenOption{WithConnectionPool(defaultMySQLMaxOpenConns, defaultMySQLMaxIdleConns, defaultMySQLConnMaxLifetime)}, opts...)

	return openMySQL(cfg.FormatDSN(), opts...)
}

// openMySQL 统一 MySQL 入口的 Open + 构造期探活（#262/#375）：Open 完成后，
// 除非 WithSkipProbe，否则 probeConn 探活并在失败时回收连接池。
func openMySQL(dsn string, opts ...OpenOption) (*gorm.DB, error) {
	db, err := Open(gormmysql.Open(dsn), opts...)
	if err != nil {
		return nil, err
	}
	if HasSkipProbe(opts...) {
		return db, nil
	}
	if err := probeConn(db); err != nil {
		return nil, err
	}
	return db, nil
}

// parseMySQLDSN 校验并解析 MySQL DSN（#375）。go-sql-driver 的 ParseDSN 会把
// 空 Addr normalize 成 127.0.0.1:3306，因此这里先用原始 DSN 识别 host 缺失，
// 再对驱动 normalize 后的 Addr 做 host:port 校验——两道都不放过。
func parseMySQLDSN(dsn string) (*gomysql.Config, error) {
	if strings.TrimSpace(dsn) == "" {
		return nil, pkgerrors.New("gormx: mysql dsn is empty")
	}
	cfg, err := gomysql.ParseDSN(dsn)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "gormx: parse mysql dsn")
	}

	_, rawAddr, ok := mysqlDSNProtocolAddr(dsn)
	if !ok {
		return nil, pkgerrors.New("gormx: parse mysql dsn: invalid protocol address")
	}
	if cfg.Net != "tcp" {
		// 非 tcp（unix socket 等）没有 host:port 语义，交给驱动解析。
		return cfg, nil
	}

	if strings.TrimSpace(rawAddr) == "" {
		return nil, pkgerrors.New("gormx: mysql host is empty (dsn)——漏配 host 会被驱动 normalize 成 127.0.0.1:3306，静默连本机")
	}
	host, port, err := net.SplitHostPort(cfg.Addr)
	if err != nil {
		return nil, pkgerrors.Wrapf(err, "gormx: mysql dsn address %q is not host:port", cfg.Addr)
	}
	if host == "" {
		return nil, pkgerrors.New("gormx: mysql host is empty (dsn)")
	}
	if port == "" {
		return nil, pkgerrors.New("gormx: mysql dsn port is empty")
	}
	p, err := strconv.Atoi(port)
	if err != nil || p < 1 || p > 65535 {
		return nil, pkgerrors.Newf("gormx: mysql port %s out of range 1..65535 (dsn)", port)
	}
	return cfg, nil
}

// mysqlDSNProtocolAddr 从原始 DSN 提取协议与地址（不套用驱动 normalize 的
// 127.0.0.1:3306 默认）。切分口径与 go-sql-driver ParseDSN 一致：最后一个
// '/' 前的最后一个 '@' 之后是 protocol[(address)]——密码/地址里可能含 '/'。
func mysqlDSNProtocolAddr(dsn string) (network, addr string, ok bool) {
	slash := strings.LastIndexByte(dsn, '/')
	if slash < 0 {
		return "", "", false
	}
	head := dsn[:slash]
	proto := head
	if at := strings.LastIndexByte(head, '@'); at >= 0 {
		proto = head[at+1:]
	}
	open := strings.IndexByte(proto, '(')
	if open < 0 {
		return proto, "", true
	}
	if !strings.HasSuffix(proto, ")") {
		return "", "", false
	}
	return proto[:open], proto[open+1 : len(proto)-1], true
}

// buildMySQLDSN 用 go-sql-driver 自家的 Config.FormatDSN 组装 DSN（#262）。
//
// 此前手工 Sprintf 依赖「读驱动源码才能确认」的隐式容忍：密码含 @/: 等靠
// ParseDSN 的反向扫描恰好不越界（实测能往返，但这是解析器实现细节而非
// 契约）；Host 为 IPv6 字面量则必坏（见 OpenMySQL 注释）。FormatDSN 是
// 驱动的规范出口：Addr 经 net.JoinHostPort 括号化、DBName 经 url.PathEscape、
// 用户/密码/库名走驱动自身的格式化-解析往返契约。连接参数与历史 DSN 逐项
// 等价（charset=utf8mb4&parseTime=True&loc=Local）。
func buildMySQLDSN(cfg MySQLConfig) (string, error) {
	mc := gomysql.NewConfig()
	mc.User = cfg.User
	mc.Passwd = cfg.Password
	mc.Net = "tcp"
	mc.Addr = net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	mc.DBName = cfg.DBName
	// Charset 选项经 Apply 注入（v1.10 起返回 error，禁 `_` 吞——常量实参
	// 下确定性成功，但错误处理纪律要求显式接住）。
	if err := mc.Apply(gomysql.Charset("utf8mb4", "")); err != nil {
		return "", pkgerrors.Wrapf(err, "gormx: build mysql dsn charset")
	}
	mc.ParseTime = true
	mc.Loc = time.Local
	return mc.FormatDSN(), nil
}

// probeConn 构造期连通性验证（#262，对齐 redisx#149）：Ping 失败时回收
// 已创建的连接池（连接可能已拨号），回收失败与 Ping 失败经 errors.Join
// 聚合上抛——两侧各自 %w 包装，errors.Is/As 判定口径不变；回收成功时
// 返回口径与历史一致（仅 Ping 错误）。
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
				pkgerrors.Wrapf(perr, "gormx: mysql ping failed"),
				pkgerrors.Wrapf(cerr, "gormx: mysql close failed"),
			)
		}
		return pkgerrors.Wrapf(perr, "gormx: mysql ping failed")
	}
	return nil
}
