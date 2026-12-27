package gormrepo

import (
	"fmt"
	"strings"
	"testing"
)

// #427 回归：NewGormRepository 对 nil db 必须构造期 fail-loud（panic 文案点名
// db is nil），不得构造「成功」、首个数据依赖调用才 nil 指针 panic。
func TestNewGormRepository_NilDBPanics(t *testing.T) {
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewGormRepository(nil) 未 panic（nil db 被静默接受）")
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, "db is nil") {
			t.Fatalf("panic 文案未点名 db is nil: %q", msg)
		}
	}()
	_ = NewGormRepository[tenantUser, int64](nil)
}
