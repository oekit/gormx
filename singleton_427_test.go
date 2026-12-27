package gormx

import (
	"fmt"
	"strings"
	"testing"
)

// #427 回归：NewSingletonRepo 对 nil db 必须构造期 fail-loud（panic 文案点名
// db is nil），不得构造「成功」、首个 Get/Create 才 nil 指针 panic。
func TestNewSingletonRepo_NilDBPanics(t *testing.T) {
	type cfg struct {
		BaseModel
		Value string
	}
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("NewSingletonRepo(nil, ...) 未 panic（nil db 被静默接受）")
		}
		if msg := fmt.Sprint(r); !strings.Contains(msg, "db is nil") {
			t.Fatalf("panic 文案未点名 db is nil: %q", msg)
		}
	}()
	_ = NewSingletonRepo[*cfg](nil, func() *cfg { return &cfg{Value: "default"} })
}
