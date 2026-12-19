package postgresdrv_test

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/postgresdrv"
	"gorm.io/gorm"
)

// missingSocket 是不存在的 unix socket：构造期不触网，探活立即失败（便于在
// 无真实 PostgreSQL 的环境里验证构造期 Ping 与 WithSkipProbe）。
const missingSocket = "/tmp/gormx-postgresdrv-no-such.sock"

// skipProbeOpts 离线构造：DNS/拨号都不会发生，验证 DSN 校验与池默认值。
func skipProbeOpts() []gormx.OpenOption {
	return []gormx.OpenOption{
		gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true}),
		gormx.WithSkipProbe(),
	}
}

func TestOpen_EmptyDSNFailFast(t *testing.T) {
	if _, err := postgresdrv.Open("  "); err == nil || !strings.Contains(err.Error(), "dsn is empty") {
		t.Fatalf("空 DSN 应构造期 fail-fast, got: %v", err)
	}
}

// TestOpen_MissingHostFailFast host 缺失构造期拒绝（#374）：pgx 会把未写
// host 的 DSN 兜到本机 socket，必须在这里拦住，不能静默连本机。
func TestOpen_MissingHostFailFast(t *testing.T) {
	for _, dsn := range []string{
		"postgres:///db",
		"postgres://app@/db",
		"postgres://:5432/db",
		"host=",
		"host=''",
		"user=app dbname=shop",
	} {
		if _, err := postgresdrv.Open(dsn); err == nil || !strings.Contains(err.Error(), "host is empty") {
			t.Errorf("DSN %q 应点名 host 为空, got: %v", dsn, err)
		}
	}
}

// TestOpen_InvalidPortFailFast port 越界/非法构造期拒绝。
func TestOpen_InvalidPortFailFast(t *testing.T) {
	for _, dsn := range []string{
		"host=127.0.0.1 port=abc dbname=shop",
		"host=127.0.0.1 port=0 dbname=shop",
		"host=127.0.0.1 port=65536 dbname=shop",
		"host=127.0.0.1 port=-1 dbname=shop",
		"postgres://app@127.0.0.1:0/shop",
	} {
		if _, err := postgresdrv.Open(dsn); err == nil || !strings.Contains(err.Error(), "out of range 1..65535") {
			t.Errorf("DSN %q 应点名合法端口区间, got: %v", dsn, err)
		}
	}
	// URL 形态的非数字端口由 net/url 在解析层拒绝（同样构造期 fail-fast）。
	if _, err := postgresdrv.Open("postgres://app@127.0.0.1:abc/shop"); err == nil ||
		!strings.Contains(err.Error(), "parse postgres dsn") {
		t.Fatalf("URL 非数字端口应构造期拒绝, got: %v", err)
	}
}

// TestOpen_PortHostCountMismatchFailFast port 数与 host 数的构造期口径与
// pgx/libpq 同款（pgconn/config.go）：恰好 1 个 port 作用于全部 host（合法）；
// port 数 >1 且 ≠ host 数 ⇒ 驱动侧本就报 could not match N port numbers to
// M hosts，构造期同口径拒绝，不猜映射关系。URL 形态的裸数字段（无冒号）
// 按 pgx 同口径视为 host 名，不是 port。
func TestOpen_PortHostCountMismatchFailFast(t *testing.T) {
	// 恰好 1 个 port：作用于全部 host，合法。
	for _, dsn := range []string{
		"postgres://app@10.0.0.1:5432,10.0.0.2:5432,10.0.0.3:5432/shop",
		"postgres://app@10.0.0.1,10.0.0.2,10.0.0.3:5432/shop",
		"host=10.0.0.1,10.0.0.2 port=5433 user=app dbname=shop",
	} {
		db, err := postgresdrv.Open(dsn, skipProbeOpts()...)
		if err != nil {
			t.Errorf("单 port 作用于全部 host 应合法, DSN %q: %v", dsn, err)
		}
		if db != nil {
			if sqlDB, derr := db.DB(); derr == nil {
				_ = sqlDB.Close()
			}
		}
	}
	// port 数 >1 且 ≠ host 数：构造期拒绝（与 pgx 报错口径一致）。URL 形态
	// 的不匹配组合会被 net/url 更早拒绝（逗号进不了合法端口段，同样构造期
	// fail-fast，见 TestOpen_MalformedDSNFailFast 同层），故此处只列
	// keyword 形态——它才是 count 校验的真实入口。
	for _, dsn := range []string{
		"host=10.0.0.1,10.0.0.2,10.0.0.3 port=5432,5433 user=app dbname=shop",
		"host=db-a,db-b,db-c port=5432,5433 user=app dbname=shop",
	} {
		if _, err := postgresdrv.Open(dsn, skipProbeOpts()...); err == nil ||
			!strings.Contains(err.Error(), "could not match") {
			t.Errorf("port 数与 host 数不匹配应拒绝, DSN %q, got: %v", dsn, err)
		}
	}
}

// TestOpen_MalformedDSNFailFast 非法 DSN 构造期拒绝（不落到 dial）。
func TestOpen_MalformedDSNFailFast(t *testing.T) {
	for _, dsn := range []string{
		"postgres://%zz",
		"garbage",
		"host='abc\\",
	} {
		if _, err := postgresdrv.Open(dsn); err == nil || !strings.Contains(err.Error(), "parse postgres dsn") {
			t.Errorf("DSN %q 应点名解析失败, got: %v", dsn, err)
		}
	}
}

// TestOpen_KeywordDSNWithSkipProbe keyword/value DSN 离线构造：成功打开且
// 连接池默认 MaxOpenConns=100（与 gormx.OpenMySQL 一致）。
func TestOpen_KeywordDSNWithSkipProbe(t *testing.T) {
	dsn := "host=" + missingSocket + " port=5432 user=app dbname=shop sslmode=disable"
	db, err := postgresdrv.Open(dsn, skipProbeOpts()...)
	if err != nil {
		t.Fatalf("keyword DSN 离线构造应成功: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	if got := sqlDB.Stats().MaxOpenConnections; got != 100 {
		t.Fatalf("默认 MaxOpenConns = %d, want 100（与 OpenMySQL 一致）", got)
	}
}

// TestOpen_URLDSNWithSkipProbe URL DSN 离线构造：构造期校验认得 URL 形态。
func TestOpen_URLDSNWithSkipProbe(t *testing.T) {
	db, err := postgresdrv.Open(
		"postgres://app:pw@127.0.0.1:5432/shop?sslmode=disable",
		skipProbeOpts()...,
	)
	if err != nil {
		t.Fatalf("URL DSN 离线构造应成功: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
}

// TestOpen_QuotedHost keyword/value 引号值（含空格）与 pgx 解析口径一致。
func TestOpen_QuotedHost(t *testing.T) {
	db, err := postgresdrv.Open(
		"host='/tmp/gormx postgresdrv socket' port=5432 user=app dbname=shop sslmode=disable",
		skipProbeOpts()...,
	)
	if err != nil {
		t.Fatalf("引号 host 离线构造应成功: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
}

// TestOpen_PoolOverride 连接池默认可被 gormx.WithConnectionPool 覆盖。
func TestOpen_PoolOverride(t *testing.T) {
	dsn := "host=" + missingSocket + " port=5432 user=app dbname=shop sslmode=disable"
	db, err := postgresdrv.Open(dsn, append(skipProbeOpts(),
		gormx.WithConnectionPool(7, 3, time.Hour))...)
	if err != nil {
		t.Fatalf("覆盖连接池的离线构造应成功: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	if got := sqlDB.Stats().MaxOpenConnections; got != 7 {
		t.Fatalf("覆盖后 MaxOpenConns = %d, want 7", got)
	}
}

// TestOpen_WithSkipProbe 构造期 Ping 与 WithSkipProbe 跳过（#374）：指向不
// 存在的 unix socket 时，未跳过必须在构造期失败并点名 ping；跳过则成功。
func TestOpen_WithSkipProbe(t *testing.T) {
	dsn := "host=" + missingSocket + " port=5432 user=app dbname=shop sslmode=disable"

	db, err := postgresdrv.Open(dsn, skipProbeOpts()...)
	if err != nil {
		t.Fatalf("WithSkipProbe 下离线构造应成功: %v", err)
	}
	if sqlDB, derr := db.DB(); derr == nil {
		_ = sqlDB.Close()
	}

	// 不带 WithSkipProbe：gorm.Open 自动 Ping 已关，追加的 probeConn 必须
	// 真实执行并失败。
	_, err = postgresdrv.Open(dsn, gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true}))
	if err == nil || !strings.Contains(err.Error(), "postgres ping failed") {
		t.Fatalf("未跳过探活时 Ping 失败必须上抛, got: %v", err)
	}
}

// TestOpen_LivePG 真实 PostgreSQL 端到端（env-gated，沿用仓内集成测试口径）：
// 构造期 Ping 成功、池默认 MaxOpenConns=100。DSN 缺失时 Skip——普通单测不
// 依赖真实 PG；CI integration job 设置 GORMX_TEST_PG_DSN 后执行。
func TestOpen_LivePG(t *testing.T) {
	dsn := os.Getenv("GORMX_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("GORMX_TEST_PG_DSN 未设置（真实 PostgreSQL 集成专用）")
	}

	db, err := postgresdrv.Open(dsn)
	if err != nil {
		t.Fatalf("postgresdrv.Open: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	if got := sqlDB.Stats().MaxOpenConnections; got != 100 {
		t.Fatalf("默认 MaxOpenConns = %d, want 100（与 OpenMySQL 一致）", got)
	}

	// WithSkipProbe：真实 PG 上构造期追加探活被跳过，入口仍应可用。
	db2, err := postgresdrv.Open(dsn, gormx.WithSkipProbe())
	if err != nil {
		t.Fatalf("WithSkipProbe 下打开应成功: %v", err)
	}
	if sqlDB2, derr := db2.DB(); derr == nil {
		defer func() { _ = sqlDB2.Close() }()
		if perr := sqlDB2.Ping(); perr != nil {
			t.Fatalf("打开后显式 Ping 应成功: %v", perr)
		}
	}
}
