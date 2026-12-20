package gormx

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/plugin/dbresolver"
)

// 本文件用独立 sqlite 文件库实证主从入口所依赖的 dbresolver 装配真的发生
// 读分拆（#383）。主从入口本身限定 MySQL/PG 方言（探活/驱动各归其位），
// 而 dbresolver 的 Register 只面对 gorm.Dialector 接口、方言中立——Sources
// 留空（写走父 ConnPool）+ Replicas 传独立 dialector，与 openMySQLCluster /
// postgresdrv.OpenCluster 的装配逐字一致。三个 sqlite 文件库充当
// master/replica0/replica1 三个「数据库」，行落在哪个文件 = 流量打在哪个
// 节点；不经 dbresolver 的带外独立句柄是「数据在哪」的裁判。

// clusterRow 主从路由证明用的最小模型。
type clusterRow struct {
	ID   int64 `gorm:"primaryKey"`
	Name string
}

type clusterSplitDB struct {
	db          *gorm.DB // 带 dbresolver 的分拆句柄（主从入口同款装配）
	masterOnly  *gorm.DB // master 文件库带外句柄
	replica0    *gorm.DB // replica0 文件库带外句柄
	replica1    *gorm.DB // replica1 文件库带外句柄
	replicasIdx int      // 副本数
}

// newSplitRoutingDB 装配「1 主 2 从」拓扑。预插副本独占行：replica0 有
// {1, r0}、replica1 有 {2, r1}，master 三行皆无——分拆句柄读得到 r0/r1、
// 写出的行只落在 master 文件，即路由面成立的最直接证据。
func newSplitRoutingDB(t *testing.T) *clusterSplitDB {
	t.Helper()
	silent := logger.Default.LogMode(logger.Silent)
	open := func(file string) *gorm.DB {
		t.Helper()
		d, err := gorm.Open(sqlite.Open(file), &gorm.Config{Logger: silent})
		if err != nil {
			t.Fatalf("open %s: %v", file, err)
		}
		if err := d.AutoMigrate(&clusterRow{}); err != nil {
			t.Fatalf("migrate %s: %v", file, err)
		}
		return d
	}

	s := &clusterSplitDB{replicasIdx: 2}
	dir := t.TempDir()
	masterFile := filepath.Join(dir, "master.db")
	replica0File := filepath.Join(dir, "replica0.db")
	replica1File := filepath.Join(dir, "replica1.db")
	s.masterOnly = open(masterFile)
	s.replica0 = open(replica0File)
	s.replica1 = open(replica1File)
	for _, rc := range []struct {
		h  *gorm.DB
		id int64
		n  string
	}{{s.replica0, 1, "r0"}, {s.replica1, 2, "r1"}} {
		if err := rc.h.Create(&clusterRow{ID: rc.id, Name: rc.n}).Error; err != nil {
			t.Fatalf("预插副本独占行: %v", err)
		}
	}

	// 分拆句柄：gormx.Open 打开 master（主从入口同款：父 ConnPool 作 Source）
	// + dbresolver.Register(Config{Replicas: ...})、Sources 留空。
	var err error
	s.db, err = Open(sqlite.Open(masterFile), WithGormOptions(&gorm.Config{Logger: silent}))
	if err != nil {
		t.Fatalf("gormx.Open master: %v", err)
	}
	replicaDialectors := []gorm.Dialector{
		sqlite.Open(replica0File),
		sqlite.Open(replica1File),
	}
	if err := s.db.Use(dbresolver.Register(dbresolver.Config{Replicas: replicaDialectors})); err != nil {
		t.Fatalf("attach dbresolver: %v", err)
	}
	t.Cleanup(func() {
		for _, d := range []*gorm.DB{s.db, s.masterOnly, s.replica0, s.replica1} {
			if sqlDB, err := d.DB(); err == nil {
				_ = sqlDB.Close()
			}
		}
	})
	return s
}

// countRows 带外句柄统计某文件库的行集合（「数据在哪」的裁判）。
func countRows(t *testing.T, h *gorm.DB) map[int64]string {
	t.Helper()
	var rows []clusterRow
	if err := h.Order("id").Find(&rows).Error; err != nil {
		t.Fatalf("带外读取: %v", err)
	}
	m := make(map[int64]string, len(rows))
	for _, r := range rows {
		m[r.ID] = r.Name
	}
	return m
}

// TestClusterRouting_ReadsHitReplicasWritesHitSource 核心读分拆证明（#383
// 验收第一条）：master 文件库预插「写专属」行、replica 文件库预插「读专属」
// 行——分拆句柄读不到 master 独占行、读得到两个副本各自的独占行；写出的
// 行只落 master 文件、副本查不到；事务内写同样只落 master；Raw select 读
// 副本、Clauses(Write) 强制读 master。
func TestClusterRouting_ReadsHitReplicasWritesHitSource(t *testing.T) {
	s := newSplitRoutingDB(t)

	// 前置事实：master 此刻没有任何行（副本独占行只在副本文件）。
	if got := countRows(t, s.masterOnly); len(got) != 0 {
		t.Fatalf("前置：master 应为空, got %v", got)
	}

	// ① 写走 Sources：INSERT 经分拆句柄后，行只落在 master 文件、副本查
	//    不到——「replica 库查不到该行」即证明写了主库。
	if err := s.db.Create(&clusterRow{ID: 10, Name: "written"}).Error; err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := countRows(t, s.masterOnly); got[10] != "written" {
		t.Fatalf("INSERT 应落 Sources(master 文件有该行), master=%v", got)
	}
	for i, rc := range []*gorm.DB{s.replica0, s.replica1} {
		if got := countRows(t, rc); len(got) != 1 || got[10] != "" {
			t.Fatalf("副本 %d 不应看到 INSERT 的行（写走主库）, got %v", i, got)
		}
	}

	// ② 事务内写恒走 Source：Transaction 包裹的写同样只落 master 文件。
	if err := s.db.Transaction(func(tx *gorm.DB) error {
		return tx.Create(&clusterRow{ID: 11, Name: "tx-written"}).Error
	}); err != nil {
		t.Fatalf("Transaction: %v", err)
	}
	if got := countRows(t, s.masterOnly); got[11] != "tx-written" {
		t.Fatalf("事务内写应恒走 Sources, master=%v", got)
	}
	for i, rc := range []*gorm.DB{s.replica0, s.replica1} {
		if got := countRows(t, rc); len(got) != 1 || got[11] != "" {
			t.Fatalf("副本 %d 不应看到事务写入的行, got %v", i, got)
		}
	}

	// ③ 读走 Replicas 且两副本都被用到：分拆句柄 Find 永远读不到 master
	//    独占行（10/11 只在 master），只可能读到 r0/r1；随机策略下 60 次
	//    Find 两个副本的独占行都应出现（单副本漏选概率 2^-60 量级）。
	seen := map[string]bool{}
	for i := 0; i < 60; i++ {
		var rows []clusterRow
		if err := s.db.Find(&rows).Error; err != nil {
			t.Fatalf("Find #%d: %v", i, err)
		}
		if len(rows) != 1 {
			t.Fatalf("Find 应命中单个副本库（各只 1 行）, got %d 行: %v", len(rows), rows)
		}
		switch rows[0].Name {
		case "r0", "r1":
			seen[rows[0].Name] = true
		default:
			t.Fatalf("读到了 master 独占行 %v——读流量漏进了 Sources", rows[0])
		}
	}
	if !seen["r0"] || !seen["r1"] {
		t.Fatalf("两个副本都应被读到（读分拆 + 多副本分摊）, seen=%v", seen)
	}

	// ④ Raw select 走 Replicas（前缀猜测口径）：读到副本独占行、读不到
	// master 独占行。Raw 命中随机副本 ⇒ 按行集合断言（任一副本都恰有 1 行）。
	var names []string
	if err := s.db.Raw("select name from cluster_rows").Scan(&names).Error; err != nil {
		t.Fatalf("Raw: %v", err)
	}
	if len(names) != 1 || (names[0] != "r0" && names[0] != "r1") {
		t.Fatalf("Raw select 应读 Replicas（恰 1 行副本独占数据）, got %v", names)
	}

	// ⑤ Clauses(dbresolver.Write) 强制走 Sources：读不到副本独占行。
	var row clusterRow
	err := s.db.Clauses(dbresolver.Write).First(&row, int64(1)).Error
	if err == nil {
		t.Fatalf("Write 强制应读 master（无 ID=1）, 却读到了副本行 %v", row)
	}
	if !strings.Contains(err.Error(), "record not found") {
		t.Fatalf("Write 强制读 master 应报 record not found, got: %v", err)
	}
}
