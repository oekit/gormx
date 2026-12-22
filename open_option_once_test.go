package gormx

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// countOpenOption 构造一个记录应用次数的 OpenOption（同包测试可直接
// 访问 openConfig 字段）。多次应用会累加，用来钉住「每个入口只解析一次」。
func countOpenOption(count *int) OpenOption {
	return func(_ *openConfig) { *count = *count + 1 }
}

// TestOpen_ParsesOptionsOnce Open 入口应用 opts 一次。
func TestOpen_ParsesOptionsOnce(t *testing.T) {
	count := 0
	db, err := Open(sqlite.Open("file:"+uuid.New().String()+"?mode=memory&cache=shared"),
		WithLogger(logger.Default.LogMode(logger.Silent)),
		countOpenOption(&count))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	sqlDB, _ := db.DB()
	t.Cleanup(func() { _ = sqlDB.Close() })
	if count != 1 {
		t.Fatalf("OpenOption 应用 %d 次, want 1（入口只解析一次）", count)
	}
}

// TestOpenMySQLCluster_ParsesOptionsOnce 集群入口只解析一次，即使逐节点
// 探活 + 装配会尝试多次打开连接（#deep-1222）。旧实现 HasSkipProbe 先应用
// 一遍 opts、装配阶段 Open 再应用一遍 ⇒ count=2。
func TestOpenMySQLCluster_ParsesOptionsOnce(t *testing.T) {
	count := 0
	bad := MySQLConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "db"}
	_, err := OpenMySQLCluster(
		MySQLClusterConfig{Master: bad, Replicas: []MySQLConfig{bad, bad}},
		WithLogger(logger.Default.LogMode(logger.Silent)),
		WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}),
		WithSkipProbe(),
		countOpenOption(&count),
	)
	// 拨号失败或装配失败都在预期内；本测试只关心选项应用次数。
	_ = err
	if count != 1 {
		t.Fatalf("OpenOption 应用 %d 次, want 1（集群入口只解析一次并复用快照）", count)
	}
}
