package gormx

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// postgresDriverImports 是**不允许出现在根包生产代码**里的 PG 驱动 import
// （#374）：根包不得为了提供 PostgreSQL 入口而链接 gorm.io/driver/postgres
// （其依赖树含 pgx 全家），PG 驱动只住 postgresdrv 子包。
var postgresDriverImports = []string{
	"gorm.io/driver/postgres",
}

// TestNoPostgresDriverImportInRootPackage 断言根包 gormx 生产代码零 PG 驱动
// import（#374）。只扫非测试 .go：测试用真实 PG 驱动做方言/集成验证，不进
// 消费方二进制。
func TestNoPostgresDriverImportInRootPackage(t *testing.T) {
	root := moduleRoot(t)
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("读根目录: %v", err)
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		path := filepath.Join(root, name)
		for _, imp := range parseImports(t, path) {
			for _, banned := range postgresDriverImports {
				if imp == banned || strings.HasPrefix(imp, banned+"/") {
					t.Errorf("%s 生产代码 import 了 PG 驱动 %q——#374 口径：PG 驱动只允许住 postgresdrv 子包", name, imp)
				}
			}
		}
	}
}

// TestPostgresDriverImportOnlyInPostgresdrv 是正对照：postgresdrv 子包确实
// 引用着 gorm.io/driver/postgres（否则上面的门禁会因「哪都没有」而空转通过）。
func TestPostgresDriverImportOnlyInPostgresdrv(t *testing.T) {
	root := moduleRoot(t)
	path := filepath.Join(root, "postgresdrv", "postgresdrv.go")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("postgresdrv/postgresdrv.go 不存在——PG 入口没有落点: %v", err)
	}
	found := false
	for _, imp := range parseImports(t, path) {
		if imp == "gorm.io/driver/postgres" {
			found = true
		}
	}
	if !found {
		t.Error("postgresdrv/postgresdrv.go 应 import gorm.io/driver/postgres")
	}
}
