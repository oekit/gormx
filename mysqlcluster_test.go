package gormx

import (
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #383 OpenMySQLCluster / OpenMySQLClusterDSN 构造期护栏。探活矩阵用
// 127.0.0.1 的保留端口（1/2）制造「拨号即拒」：探测在秒级失败，不触 10s
// 超时窗。读分拆本体（dbresolver 路由面）的实证见 cluster_routing_test.go
// ——主从入口限定 MySQL/PG 方言，路由语义以方言中立的 dbresolver 装配
// （sqlite 文件库）证明。

func clusterTestMasterCfg(port int) MySQLConfig {
	return MySQLConfig{Host: "127.0.0.1", Port: port, User: "app", Password: "pw", DBName: "shop"}
}

// TestOpenMySQLCluster_EmptyReplicasFailFast Replicas 空列表构造期拒绝
// （主从至少 1 从库，单节点请用 OpenMySQL）。
func TestOpenMySQLCluster_EmptyReplicasFailFast(t *testing.T) {
	_, err := OpenMySQLCluster(MySQLClusterConfig{Master: clusterTestMasterCfg(3306)})
	if err == nil {
		t.Fatal("Replicas 空列表必须构造期 fail-fast")
	}
	if !strings.Contains(err.Error(), "replicas is empty") {
		t.Fatalf("错误应点名 replicas 为空, got: %v", err)
	}
	if !strings.Contains(err.Error(), "OpenMySQL") {
		t.Fatalf("错误应指路单节点入口 OpenMySQL, got: %v", err)
	}
}

// TestOpenMySQLCluster_MasterFailFastBeforeDial master 校验与 OpenMySQL 同款
// 且发生在拨号前（host 空 / port 越界不发起任何连接）。
func TestOpenMySQLCluster_MasterFailFastBeforeDial(t *testing.T) {
	_, err := OpenMySQLCluster(MySQLClusterConfig{
		Master:   MySQLConfig{Host: "", Port: 3306},
		Replicas: []MySQLConfig{clusterTestMasterCfg(3306)},
	})
	if err == nil || !strings.Contains(err.Error(), "host is empty") {
		t.Fatalf("master host 空应构造期 fail-fast, got: %v", err)
	}

	_, err = OpenMySQLCluster(MySQLClusterConfig{
		Master:   clusterTestMasterCfg(0),
		Replicas: []MySQLConfig{clusterTestMasterCfg(3306)},
	})
	if err == nil || !strings.Contains(err.Error(), "out of range 1..65535") {
		t.Fatalf("master port 越界应构造期 fail-fast, got: %v", err)
	}
}

// TestOpenMySQLCluster_ReplicaFailFastBeforeDial 逐副本校验且错误点名
// replica[i]（下标定位到具体缺口节点）。
func TestOpenMySQLCluster_ReplicaFailFastBeforeDial(t *testing.T) {
	_, err := OpenMySQLCluster(MySQLClusterConfig{
		Master: clusterTestMasterCfg(3306),
		Replicas: []MySQLConfig{
			clusterTestMasterCfg(3307),
			{Host: "127.0.0.1", Port: 99999},
		},
	})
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

// TestOpenMySQLClusterDSN_EmptyReplicasFailFast DSN 变体同样拒绝空从库列表。
func TestOpenMySQLClusterDSN_EmptyReplicasFailFast(t *testing.T) {
	_, err := OpenMySQLClusterDSN("app:pw@tcp(127.0.0.1:3306)/shop", nil)
	if err == nil || !strings.Contains(err.Error(), "replicas is empty") {
		t.Fatalf("DSN 变体空 replicas 应 fail-fast, got: %v", err)
	}
}

// TestOpenMySQLClusterDSN_MalformedFailFast master / 逐副本 DSN 校验（#375
// 同款口径），副本错误点名 replica[i]。
func TestOpenMySQLClusterDSN_MalformedFailFast(t *testing.T) {
	_, err := OpenMySQLClusterDSN("not-a-dsn", []string{"app:pw@tcp(127.0.0.1:3307)/shop"})
	if err == nil || !strings.Contains(err.Error(), "parse mysql dsn") {
		t.Fatalf("master 非法 DSN 应构造期 fail-fast, got: %v", err)
	}

	_, err = OpenMySQLClusterDSN(
		"app:pw@tcp(127.0.0.1:3306)/shop",
		[]string{"app:pw@/shop"}, // tcp 缺省形态漏 host（驱动会 normalize 成 127.0.0.1）
	)
	if err == nil {
		t.Fatal("副本漏 host 的 DSN 必须构造期 fail-fast")
	}
	if !strings.Contains(err.Error(), "replica[0]") {
		t.Fatalf("错误应点名 replica[0], got: %v", err)
	}
}

// TestOpenMySQLCluster_ProbeFailuresAggregated 探活矩阵：master 与 replica[0]
// 均不可达（127.0.0.1 保留端口，拨号即拒）⇒ 构造失败、全部节点探测完聚合
// 上抛、错误点名每个失败节点（#149 口径：errors.Join 聚合）。
func TestOpenMySQLCluster_ProbeFailuresAggregated(t *testing.T) {
	_, err := OpenMySQLCluster(MySQLClusterConfig{
		Master:   clusterTestMasterCfg(1), // 保留端口，拨号即拒
		Replicas: []MySQLConfig{clusterTestMasterCfg(2)},
	})
	if err == nil {
		t.Fatal("master/replica 均不可达必须构造失败")
	}
	for _, want := range []string{"master", "replica[0]"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("聚合错误应点名 %s, got: %v", want, err)
		}
	}
	// errors.Join 聚合形态：Unwrap() []error 下两条节点错误并存。
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok || len(joined.Unwrap()) != 2 {
		t.Fatalf("应为 errors.Join 聚合的 2 条节点错误, got: %T", err)
	}
}

// TestOpenMySQLClusterDSN_ProbeFailureNamesReplica DSN 变体探活失败同样点名
// replica[i]。
func TestOpenMySQLClusterDSN_ProbeFailureNamesReplica(t *testing.T) {
	_, err := OpenMySQLClusterDSN(
		"app:pw@tcp(127.0.0.1:3306)/shop",
		[]string{
			"app:pw@tcp(127.0.0.1:3307)/shop",
			"app:pw@tcp(127.0.0.1:1)/shop", // 不可达副本
		},
	)
	if err == nil {
		t.Fatal("replica[1] 不可达必须构造失败")
	}
	if !strings.Contains(err.Error(), "replica[1]") {
		t.Fatalf("聚合错误应点名 replica[1], got: %v", err)
	}
}

// TestOpenMySQLCluster_WithSkipProbeSkipsPreflight WithSkipProbe 跳过的是
// 本入口追加的逐节点探活：无开关 ⇒ 聚合错误点名 master/replica[i]（全部
// 节点探测）；带开关 ⇒ 前置探测不发生，错误是 gorm.Open 对 master 的裸
// dial 失败（不含节点标签、不含 ping 字样）。MySQL dialector 的 Initialize
// 自带版本查询拨号（gorm.Open 对 MySQL 必拨号），与单节点 OpenMySQL 同款
// ——WithSkipProbe 并不等于「对死地址也全绿」，全绿构造的实证走 PG 入口
// （lazy connect，见 postgresdrv 的 TestOpenCluster_WithSkipProbeGreenPath）。
func TestOpenMySQLCluster_WithSkipProbeSkipsPreflight(t *testing.T) {
	cfg := MySQLClusterConfig{
		Master:   clusterTestMasterCfg(1),
		Replicas: []MySQLConfig{clusterTestMasterCfg(2), clusterTestMasterCfg(3)},
	}

	_, err := OpenMySQLCluster(cfg,
		WithGormOptions(&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}))
	if err == nil {
		t.Fatal("不可达拓扑必须构造失败")
	}
	for _, want := range []string{"node master", "node replica[0]", "node replica[1]"} {
		if !strings.Contains(err.Error(), want) {
			t.Fatalf("默认路径应逐节点探活并点名 %s, got: %v", want, err)
		}
	}

	_, err = OpenMySQLCluster(cfg,
		WithSkipProbe(),
		WithGormOptions(&gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}),
	)
	if err == nil {
		t.Fatal("跳过探活后仍应在 master gorm.Open 处失败（地址不可达）")
	}
	for _, banned := range []string{"node master", "replica[", "ping failed"} {
		if strings.Contains(err.Error(), banned) {
			t.Fatalf("WithSkipProbe 不应再发生逐节点探活（错误含 %q）, got: %v", banned, err)
		}
	}
}
