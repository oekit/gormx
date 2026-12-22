package gormx

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm/logger"
)

func TestNewLogger(t *testing.T) {
	l := NewLogger(logger.Config{
		SlowThreshold: time.Second,
		LogLevel:      logger.Warn,
	})
	if l == nil {
		t.Fatal("expected non-nil Logger")
	}
	if l.LogMode(logger.Warn) == nil {
		t.Error("expected non-nil from LogMode")
	}
}

func TestNewDefaultLogger(t *testing.T) {
	l := NewDefaultLogger()
	if l == nil {
		t.Fatal("expected non-nil")
	}
	lm := l.LogMode(logger.Info)
	if lm == nil {
		t.Error("expected non-nil from LogMode")
	}
}

func TestLogger_LogMode_ReturnsNewLogger(t *testing.T) {
	l := NewDefaultLogger()
	modes := []logger.LogLevel{
		logger.Silent,
		logger.Error,
		logger.Warn,
		logger.Info,
	}
	for _, m := range modes {
		got := l.LogMode(m)
		if got == nil {
			t.Errorf("expected non-nil for level %v", m)
		}
	}
}

func TestLogger_InfoWarnError(t *testing.T) {
	l := NewDefaultLogger()
	ctx := context.Background()

	// 不 panic 即可（gorm logger 契约为 printf 风格）
	l.Info(ctx, "info message %s", "kv")
	l.Warn(ctx, "warn message %s", "kv")
	l.Error(ctx, "error message %s", "kv")
}

func TestLogger_Trace(t *testing.T) {
	l := NewDefaultLogger()
	ctx := context.Background()

	// 慢 query 路径: begin time 早于 SlowThreshold
	begin := time.Now().Add(-2 * time.Second)
	rows := int64(5)
	fc := func() (string, int64) {
		return "SELECT 1", rows
	}
	l.Trace(ctx, begin, fc, nil)

	// 错误路径
	l.Trace(ctx, begin, fc, context.Canceled)

	// 快 query (rowsAffected = 0)
	fc2 := func() (string, int64) {
		return "SELECT 0", 0
	}
	l.Trace(ctx, time.Now(), fc2, nil)
}

// TestNewDefaultLogger_DefaultLevelWarn 钉住安全默认（#deep-1222）：
// 默认 Logger 必须是 Warn 级别——Info 级 SQL 日志含完整绑定值
// （password/token 等随写路径外泄），安全默认只保留慢查询/错误 SQL。
func TestNewDefaultLogger_DefaultLevelWarn(t *testing.T) {
	l := NewDefaultLogger()
	if l.LogLevel != logger.Warn {
		t.Fatalf("NewDefaultLogger LogLevel = %v, want %v（安全默认：Warn）", l.LogLevel, logger.Warn)
	}
}

// TestLogger_DefaultWarnLogsSlowAndError 默认 Warn 级仍要能观测慢查询与
// 错误 SQL（只关闭全量 SQL，不是 Silent）。
func TestLogger_DefaultWarnLogsSlowAndError(t *testing.T) {
	ctx := context.Background()
	fc := func(sql string) func() (string, int64) {
		return func() (string, int64) { return sql, 1 }
	}
	buf := captureStdLog(t)
	l := NewDefaultLogger()

	l.Trace(ctx, time.Now().Add(-2*time.Second), fc("SELECT slow_default"), nil)
	if out := buf.String(); !strings.Contains(out, "slow SQL") || !strings.Contains(out, "SELECT slow_default") {
		t.Errorf("Warn 默认应输出慢查询 SQL, got: %q", out)
	}

	buf.Reset()
	l.Trace(ctx, time.Now(), fc("SELECT err_default"), errors.New("boom"))
	if out := buf.String(); !strings.Contains(out, "SQL error") || !strings.Contains(out, "SELECT err_default") {
		t.Errorf("Warn 默认应输出错误 SQL, got: %q", out)
	}

	buf.Reset()
	l.Trace(ctx, time.Now(), fc("SELECT fast_default"), nil)
	if out := buf.String(); strings.Contains(out, "SELECT fast_default") {
		t.Errorf("Warn 默认不应输出普通快查询 SQL, got: %q", out)
	}
}

// TestLogger_InfoOptInLogsFastSQL 显式 LogMode(logger.Info) 是获取全量
// SQL 的文档化入口（可配合 WithRedactColumns 脱敏）。
func TestLogger_InfoOptInLogsFastSQL(t *testing.T) {
	buf := captureStdLog(t)
	l := NewDefaultLogger().LogMode(logger.Info)
	l.Trace(context.Background(), time.Now(), func() (string, int64) {
		return "SELECT info_opt_in", 0
	}, nil)
	if out := buf.String(); !strings.Contains(out, "SELECT info_opt_in") {
		t.Errorf("显式 Info 级应输出全量 SQL, got: %q", out)
	}
}

// TestOpen_DefaultLoggerWarnLevel Open 不传 Logger 时注入的默认 Logger 也
// 必须是 Warn（此前 Open 强制 .LogMode(Info) 绕过了安全默认）。
func TestOpen_DefaultLoggerWarnLevel(t *testing.T) {
	db, err := Open(sqlite.Open("file:" + uuid.New().String() + "?mode=memory&cache=shared"))
	if err != nil {
		t.Fatal(err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	l, ok := db.Logger.(*Logger)
	if !ok {
		t.Fatalf("默认 Logger 类型 = %T, want *Logger", db.Logger)
	}
	if l.LogLevel != logger.Warn {
		t.Fatalf("Open 默认 Logger LogLevel = %v, want %v", l.LogLevel, logger.Warn)
	}
}
