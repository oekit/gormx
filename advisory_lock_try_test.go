package gormx

import (
	"context"
	"errors"
	"testing"

	"gorm.io/gorm"
)

func TestTryRunWithAdvisoryLock_NilGuards(t *testing.T) {
	if _, err := TryRunWithAdvisoryLock(context.Background(), nil, 1, 0, func(*gorm.DB) error { return nil }); err == nil {
		t.Fatal("nil db must fail")
	}
	db := &gorm.DB{}
	if _, err := TryRunWithAdvisoryLock(context.Background(), db, 1, 0, nil); err == nil {
		t.Fatal("nil fn must fail")
	}
}

// TestTryAdvisoryLockSQLs_DialectDispatch 非阻塞锁的方言 SQL 纯函数。
func TestTryAdvisoryLockSQLs_DialectDispatch(t *testing.T) {
	lock, unlock, err := tryAdvisoryLockSQLs("mysql")
	if err != nil {
		t.Fatal(err)
	}
	if lock != "SELECT GET_LOCK(CAST(? AS CHAR), 0)" || unlock != "SELECT RELEASE_LOCK(CAST(? AS CHAR))" {
		t.Fatalf("mysql sqls: %q / %q", lock, unlock)
	}
	lock, unlock, err = tryAdvisoryLockSQLs("postgres")
	if err != nil {
		t.Fatal(err)
	}
	if lock != "SELECT pg_try_advisory_lock(?)" || unlock != "SELECT pg_advisory_unlock(?)" {
		t.Fatalf("pg sqls: %q / %q", lock, unlock)
	}
	if _, _, err = tryAdvisoryLockSQLs("sqlite"); !errors.Is(err, ErrAdvisoryLockUnsupported) {
		t.Fatalf("sqlite 应返回 ErrAdvisoryLockUnsupported, got %v", err)
	}
}
