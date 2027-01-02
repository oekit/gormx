package gormx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/oekit/logx"
	"github.com/oekit/pkg/contextx"
	"gorm.io/gorm"
)

// TryRunWithAdvisoryLock attempts a non-blocking session advisory lock for
// key and enters fn only if acquired. It returns (false, nil) when the lock is
// busy. Acquisition, fn and release stay on one connection (unless db is
// already bound to a transaction or sql.Conn, in which case that session is
// reused). Release uses a detached context bounded by cleanupTimeout.
func TryRunWithAdvisoryLock(ctx context.Context, db *gorm.DB, key int64, cleanupTimeout time.Duration, fn func(tx *gorm.DB) error) (bool, error) {
	if db == nil {
		return false, errors.New("gormx: TryRunWithAdvisoryLock db must not be nil")
	}
	if fn == nil {
		return false, errors.New("gormx: TryRunWithAdvisoryLock fn must not be nil")
	}
	ctx = contextx.OrBackground(ctx)
	if cleanupTimeout <= 0 {
		cleanupTimeout = 3 * time.Second
	}
	db = db.WithContext(ctx)
	dialect := db.Name()
	lockSQL, unlockSQL, err := tryAdvisoryLockSQLs(dialect)
	if err != nil {
		return false, err
	}
	var ran bool
	run := func(conn *gorm.DB) error {
		acquired, lockErr := tryLock(conn, dialect, lockSQL, key)
		if lockErr != nil {
			discardConn(conn)
			return lockErr
		}
		if !acquired {
			return nil
		}
		defer releaseTryLock(conn, dialect, unlockSQL, key, cleanupTimeout)
		ran = true
		return fn(conn.WithContext(ctx))
	}
	switch db.Statement.ConnPool.(type) {
	case *sql.Conn, gorm.TxCommitter:
		err = run(db)
	default:
		err = db.Connection(run)
	}
	return ran, err
}

// tryAdvisoryLockSQLs 按方言返回非阻塞咨询锁的 (拿锁, 解锁) SQL。
func tryAdvisoryLockSQLs(dialect string) (lockSQL, unlockSQL string, err error) {
	switch dialect {
	case "mysql":
		// GET_LOCK 的参数是字符串语义；MariaDB 11.4 起拒绝 bigint bind 参数。
		return "SELECT GET_LOCK(CAST(? AS CHAR), 0)", "SELECT RELEASE_LOCK(CAST(? AS CHAR))", nil
	case "postgres":
		return "SELECT pg_try_advisory_lock(?)", "SELECT pg_advisory_unlock(?)", nil
	default:
		return "", "", fmt.Errorf("%w: %q（支持 postgres / mysql）", ErrAdvisoryLockUnsupported, dialect)
	}
}

func tryLock(conn *gorm.DB, dialect, sqlText string, key int64) (bool, error) {
	if dialect == "postgres" {
		var ok bool
		if err := conn.Raw(sqlText, key).Scan(&ok).Error; err != nil {
			return false, fmt.Errorf("gormx: advisory lock try acquire (key=%d): %w", key, err)
		}
		return ok, nil
	}
	var got sql.NullInt64
	if err := conn.Raw(sqlText, key).Scan(&got).Error; err != nil {
		return false, fmt.Errorf("gormx: advisory lock try acquire (key=%d): %w", key, err)
	}
	return got.Valid && got.Int64 == 1, nil
}

func releaseTryLock(conn *gorm.DB, dialect, sqlText string, key int64, cleanupTimeout time.Duration) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(contextx.OrBackground(conn.Statement.Context)), cleanupTimeout)
	defer cancel()
	var ok bool
	var err error
	if dialect == "postgres" {
		err = conn.WithContext(cleanup).Raw(sqlText, key).Scan(&ok).Error
	} else {
		var released sql.NullInt64
		err = conn.WithContext(cleanup).Raw(sqlText, key).Scan(&released).Error
		ok = released.Valid && released.Int64 == 1
	}
	if err != nil || !ok {
		// The connection may still hold the lock: quarantine it instead of
		// returning it to the pool.
		discardConn(conn)
		logx.Warnf("gormx: advisory unlock failed (key=%d, released=%v, err=%v); connection discarded", key, ok, err)
	}
}

func discardConn(db *gorm.DB) {
	if conn, ok := db.Statement.ConnPool.(*sql.Conn); ok {
		// ErrBadConn 是丢弃连接的机制本身（database/sql 见哨兵即弃用该连接），
		// 但返回值仍需显式处置（仓规：所有 error 禁止 `_` 忽略）——非哨兵的
		// 意外错误留痕，语义对齐 auditseal RELEASE_LOCK 失败 logx.Warn 先例。
		if err := conn.Raw(func(any) error { return driver.ErrBadConn }); err != nil && !errors.Is(err, driver.ErrBadConn) {
			logx.Warnf("gormx: discard connection: %v", err)
		}
	}
}
