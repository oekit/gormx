package postgresdrv_test

import (
	"strings"
	"testing"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/internal/openconfig"
	"github.com/oekit/gormx/postgresdrv"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func TestOpenCluster_ValidationMatrix(t *testing.T) {
	const goodMaster = "host=127.0.0.1 port=5432 user=u dbname=shop sslmode=disable"
	const goodReplica = "host=127.0.0.2 port=5432 user=u dbname=shop sslmode=disable"
	cases := []struct {
		name     string
		master   string
		replicas []string
		want     string
	}{
		{"master empty", "  ", []string{goodReplica}, "cluster master"},
		{"master missing host", "postgres:///db", []string{goodReplica}, "cluster master"},
		{"replicas empty", goodMaster, nil, "at least one replica"},
		{"replica missing host", goodMaster, []string{goodReplica, "postgres:///db"}, "cluster replica[1]"},
		{"replica bad port", goodMaster, []string{"host=127.0.0.2 port=0 dbname=shop"}, "cluster replica[0]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := postgresdrv.OpenCluster(tc.master, tc.replicas)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestOpenCluster_ProbeAggregatesAllNodes(t *testing.T) {
	const bad = "host=127.0.0.1 port=1 user=u dbname=shop sslmode=disable"
	_, err := postgresdrv.OpenCluster(bad, []string{bad, bad},
		gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}))
	if err == nil {
		t.Fatal("expected probe failure for unreachable nodes")
	}
	for _, node := range []string{"cluster master", "cluster replica[0]", "cluster replica[1]"} {
		if !strings.Contains(err.Error(), node) {
			t.Errorf("aggregated error should name %q: %v", node, err)
		}
	}
}

func TestOpenCluster_SkipProbeAssemblesWithoutDial(t *testing.T) {
	const bad = "host=127.0.0.1 port=1 user=u dbname=shop sslmode=disable"
	db, err := postgresdrv.OpenCluster(bad, []string{bad},
		gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}),
		gormx.WithSkipProbe())
	if err != nil {
		t.Fatalf("skip probe should assemble without dialing: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
}

// TestOpenCluster_ParsesOptionsOnce 钉住 #deep-1222：postgresdrv 集群入口
// 只解析一遍 OpenOption（旧实现 HasSkipProbe 预扫一遍 + 装配 Open 再应用
// 一遍/多遍 ⇒ 带副作用选项重复执行）。
func TestOpenCluster_ParsesOptionsOnce(t *testing.T) {
	const bad = "host=127.0.0.1 port=1 user=u dbname=shop sslmode=disable"
	count := 0
	counting := gormx.OpenOption(func(_ *openconfig.Config) { count++ })
	db, err := postgresdrv.OpenCluster(bad, []string{bad},
		gormx.WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}),
		gormx.WithSkipProbe(),
		counting,
	)
	if err != nil {
		t.Fatalf("skip probe should assemble without dialing: %v", err)
	}
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db handle: %v", err)
	}
	if err := sqlDB.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	if count != 1 {
		t.Fatalf("OpenOption 应用 %d 次, want 1（入口只解析一次）", count)
	}
}
