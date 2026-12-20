package postgresdrv

import (
	"strings"
	"testing"
	"time"

	"github.com/oekit/gormx"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #383 OpenCluster 构造期护栏。探活矩阵用 127.0.0.1 保留端口（1/2）制造
// 「拨号即拒」：pgx 拨号在秒级失败，不触 10s 超时窗。PG dialector 的
// gorm.Open 是 lazy connect（Initialize 不拨号、自动 Ping 可经
// DisableAutomaticPing 关闭）⇒ WithSkipProbe + DisableAutomaticPing 下可对
// 不可达地址做「构造全绿」的实证（MySQL dialector 的 Initialize 自带版本
// 查询拨号，做不到这一点，见根包 mysqlcluster_test.go 的口径说明）。

// TestOpenCluster_EmptyReplicasFailFast Replicas 空列表构造期拒绝（主从
// 至少 1 从库，单节点请用 Open）。
func TestOpenCluster_EmptyReplicasFailFast(t *testing.T) {
	_, err := OpenCluster("host=127.0.0.1 port=5432 dbname=shop", nil)
	if err == nil {
		t.Fatal("Replicas 空列表必须构造期 fail-fast")
	}
	if !strings.Contains(err.Error(), "replicas is empty") {
		t.Fatalf("错误应点名 replicas 为空, got: %v", err)
	}
	if !strings.Contains(err.Error(), "postgresdrv.Open") {
		t.Fatalf("错误应指路单节点入口 postgresdrv.Open, got: %v", err)
	}
}

// TestOpenCluster_MasterDSNFailFastBeforeDial master 校验与 Open 同款且发生
// 在拨号前（空 DSN / 未显式给 host）。
func TestOpenCluster_MasterDSNFailFastBeforeDial(t *testing.T) {
	_, err := OpenCluster("", []string{"host=127.0.0.1 port=5432 dbname=shop"})
	if err == nil || !strings.Contains(err.Error(), "dsn is empty") {
		t.Fatalf("master 空 DSN 应构造期 fail-fast, got: %v", err)
	}

	_, err = OpenCluster("dbname=shop", []string{"host=127.0.0.1 port=5432 dbname=shop"})
	if err == nil || !strings.Contains(err.Error(), "host is empty") {
		t.Fatalf("master 漏 host 应构造期 fail-fast, got: %v", err)
	}
}

// TestOpenCluster_ReplicaDSNFailFastBeforeDial 逐副本校验且错误点名
// replica[i]。
func TestOpenCluster_ReplicaDSNFailFastBeforeDial(t *testing.T) {
	_, err := OpenCluster(
		"host=127.0.0.1 port=5432 dbname=shop",
		[]string{
			"host=127.0.0.1 port=5433 dbname=shop",
			"host=127.0.0.1 port=99999 dbname=shop", // port 越界
		},
	)
	if err == nil {
		t.Fatal("副本 port 越界必须构造期 fail-fast")
	}
	if !strings.Contains(err.Error(), "replica[1]") {
		t.Fatalf("错误应点名 replica[1], got: %v", err)
	}
	if !strings.Contains(err.Error(), "out of range 1..65535") {
		t.Fatalf("错误应透传副本校验明细, got: %v", err)
	}
}

// TestOpenCluster_ProbeFailuresAggregated 探活矩阵：master 与 replica[0]
// 均不可达 ⇒ 构造失败、全部节点探测完聚合上抛、错误点名每个失败节点
// （#149 口径）。
func TestOpenCluster_ProbeFailuresAggregated(t *testing.T) {
	_, err := OpenCluster(
		"host=127.0.0.1 port=1 dbname=shop", // 保留端口，拨号即拒
		[]string{"host=127.0.0.1 port=2 dbname=shop"},
	)
	if err == nil {
		t.Fatal("master/replica 均不可达必须构造失败")
	}
	for _, want := range []string{"master", "replica[0]"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("聚合错误应点名 %s, got: %v", want, err)
		}
	}
}

// TestOpenCluster_WithSkipProbeGreenPath WithSkipProbe 跳过入口追加的逐节点
// 探活；PG lazy connect + DisableAutomaticPing 下不可达地址构造仍全绿——
// 证明装配面（master 池默认 + dbresolver 副本挂载）本身成立：master 池默认
// 100/10/30m 生效、池覆盖后写者生效（#76）。
func TestOpenCluster_WithSkipProbeGreenPath(t *testing.T) {
	silent := &gorm.Config{
		Logger:               logger.Default.LogMode(logger.Silent),
		DisableAutomaticPing: true,
	}

	db, err := OpenCluster(
		"host=127.0.0.1 port=1 dbname=shop",
		[]string{"host=127.0.0.1 port=2 dbname=shop"},
		gormx.WithSkipProbe(),
		gormx.WithGormOptions(silent),
	)
	if err != nil {
		t.Fatalf("WithSkipProbe 应全绿构造: %v", err)
	}
	t.Cleanup(func() {
		if cl, cerr := db.DB(); cerr == nil {
			_ = cl.Close()
		}
	})

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	if stats := sqlDB.Stats(); stats.MaxOpenConnections != 100 {
		t.Fatalf("master 池默认 MaxOpenConns=100 应生效, got %d", stats.MaxOpenConnections)
	}
}

// TestOpenCluster_WithSkipProbePoolOverride 调用方 WithConnectionPool 后写者
// 生效（#76：maxOpen 在前）。
func TestOpenCluster_WithSkipProbePoolOverride(t *testing.T) {
	db, err := OpenCluster(
		"host=127.0.0.1 port=1 dbname=shop",
		[]string{"host=127.0.0.1 port=2 dbname=shop"},
		gormx.WithSkipProbe(),
		gormx.WithConnectionPool(7, 2, time.Hour),
		gormx.WithGormOptions(&gorm.Config{
			Logger:               logger.Default.LogMode(logger.Silent),
			DisableAutomaticPing: true,
		}),
	)
	if err != nil {
		t.Fatalf("构造: %v", err)
	}
	t.Cleanup(func() {
		if cl, cerr := db.DB(); cerr == nil {
			_ = cl.Close()
		}
	})

	sqlDB, err := db.DB()
	if err != nil {
		t.Fatalf("db.DB(): %v", err)
	}
	if stats := sqlDB.Stats(); stats.MaxOpenConnections != 7 {
		t.Fatalf("显式 WithConnectionPool(7,…) 应覆盖默认, got %d", stats.MaxOpenConnections)
	}
}
