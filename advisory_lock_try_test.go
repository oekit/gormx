package gormx

import (
	"context"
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
