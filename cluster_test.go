package gormx

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type clusterProbeRow struct {
	ID   uint `gorm:"primaryKey"`
	Name string
}

func silentOpenOpt() OpenOption {
	return WithLogger(logger.Default.LogMode(logger.Silent))
}

func TestOpenMySQLCluster_ValidationMatrix(t *testing.T) {
	valid := MySQLConfig{Host: "127.0.0.1", Port: 3306, User: "u", DBName: "db"}
	cases := []struct {
		name string
		cfg  MySQLClusterConfig
		want string
	}{
		{"master host empty", MySQLClusterConfig{Master: MySQLConfig{Port: 3306}, Replicas: []MySQLConfig{valid}}, "mysql cluster master"},
		{"master port out of range", MySQLClusterConfig{Master: MySQLConfig{Host: "m", Port: 0}, Replicas: []MySQLConfig{valid}}, "mysql cluster master"},
		{"replicas empty", MySQLClusterConfig{Master: valid}, "at least one replica"},
		{"replica host empty", MySQLClusterConfig{Master: valid, Replicas: []MySQLConfig{{Port: 3306}}}, "mysql cluster replica[0]"},
		{"replica port out of range", MySQLClusterConfig{Master: valid, Replicas: []MySQLConfig{valid, {Host: "r2", Port: 70000}}}, "mysql cluster replica[1]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := OpenMySQLCluster(tc.cfg)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestOpenMySQLClusterDSN_ValidationMatrix(t *testing.T) {
	const goodMaster = "u:p@tcp(127.0.0.1:3306)/db"
	const goodReplica = "u:p@tcp(127.0.0.2:3306)/db"
	cases := []struct {
		name     string
		master   string
		replicas []string
		want     string
	}{
		{"master empty", "  ", []string{goodReplica}, "mysql cluster master"},
		{"master host empty", "u@/db", []string{goodReplica}, "mysql cluster master"},
		{"replicas empty", goodMaster, nil, "at least one replica"},
		{"replica invalid", goodMaster, []string{goodReplica, "u@/db"}, "mysql cluster replica[1]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := OpenMySQLClusterDSN(tc.master, tc.replicas)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("want error containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestOpenMySQLCluster_ProbeAggregatesAllNodes(t *testing.T) {
	bad := MySQLConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "db"}
	cfg := MySQLClusterConfig{Master: bad, Replicas: []MySQLConfig{bad, bad}}
	_, err := OpenMySQLCluster(cfg,
		WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}))
	if err == nil {
		t.Fatal("expected probe failure for unreachable nodes")
	}
	for _, node := range []string{"cluster master", "cluster replica[0]", "cluster replica[1]"} {
		if !strings.Contains(err.Error(), node) {
			t.Errorf("aggregated error should name %q: %v", node, err)
		}
	}
}

func TestOpenMySQLCluster_SkipProbeSkipsEntryProbe(t *testing.T) {
	cfg := MySQLClusterConfig{
		Master:   MySQLConfig{Host: "127.0.0.1", Port: 1, User: "u", DBName: "db"},
		Replicas: []MySQLConfig{{Host: "127.0.0.1", Port: 1, User: "u", DBName: "db"}},
	}
	_, err := OpenMySQLCluster(cfg,
		WithGormOptions(&gorm.Config{DisableAutomaticPing: true, Logger: logger.Default.LogMode(logger.Silent)}),
		WithSkipProbe())
	if err == nil {
		t.Fatal("mysql dialector 的 gorm.Open 自带 SELECT VERSION() 初始化（附带发现），skipProbe 只跳过入口追加探测")
	}
	if strings.Contains(err.Error(), "probe failed") || strings.Contains(err.Error(), "ping failed") {
		t.Fatalf("WithSkipProbe 应跳过入口逐节点探活，got: %v", err)
	}
	if !strings.Contains(err.Error(), "open cluster master failed") {
		t.Fatalf("应停在装配期 gorm.Open：%v", err)
	}
}

func TestMySQLCluster_ReadSplitSQLite(t *testing.T) {
	dir := t.TempDir()
	masterPath := filepath.Join(dir, "master.db")
	replicaPath := filepath.Join(dir, "replica.db")
	silent := &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)}

	masterRaw, err := gorm.Open(sqlite.Open(masterPath), silent)
	if err != nil {
		t.Fatal(err)
	}
	if mErr := masterRaw.AutoMigrate(&clusterProbeRow{}); mErr != nil {
		t.Fatal(mErr)
	}
	if sdb, dbErr := masterRaw.DB(); dbErr == nil {
		_ = sdb.Close()
	}
	replicaRaw, err := gorm.Open(sqlite.Open(replicaPath), silent)
	if err != nil {
		t.Fatal(err)
	}
	if rErr := replicaRaw.AutoMigrate(&clusterProbeRow{}); rErr != nil {
		t.Fatal(rErr)
	}
	if cErr := replicaRaw.Create(&clusterProbeRow{Name: "from-replica"}).Error; cErr != nil {
		t.Fatal(cErr)
	}
	if sdb, dbErr := replicaRaw.DB(); dbErr == nil {
		_ = sdb.Close()
	}

	db, err := assembleCluster(sqlite.Open(masterPath), []gorm.Dialector{sqlite.Open(replicaPath)},
		parseOpenOptions(silentOpenOpt(), WithGormOptions(&gorm.Config{DisableAutomaticPing: true})))
	if err != nil {
		t.Fatal(err)
	}
	if sdb, dbErr := db.DB(); dbErr == nil {
		defer func() { _ = sdb.Close() }()
	}

	// Write routes to master.
	if wErr := db.Create(&clusterProbeRow{Name: "from-master"}).Error; wErr != nil {
		t.Fatalf("create via cluster: %v", wErr)
	}
	// Read routes to replica: sees replica's pre-inserted row only.
	var rows []clusterProbeRow
	if fErr := db.Find(&rows).Error; fErr != nil {
		t.Fatalf("find via cluster: %v", fErr)
	}
	if len(rows) != 1 || rows[0].Name != "from-replica" {
		t.Fatalf("read should hit replica only, got %+v", rows)
	}
	// Transaction writes always go to master.
	if tErr := db.Transaction(func(tx *gorm.DB) error {
		return tx.Create(&clusterProbeRow{Name: "from-tx"}).Error
	}); tErr != nil {
		t.Fatalf("tx create: %v", tErr)
	}

	mchk, err := gorm.Open(sqlite.Open(masterPath), silent)
	if err != nil {
		t.Fatal(err)
	}
	if sdb, dbErr := mchk.DB(); dbErr == nil {
		defer func() { _ = sdb.Close() }()
	}
	var mrows []clusterProbeRow
	if qErr := mchk.Find(&mrows).Error; qErr != nil {
		t.Fatal(qErr)
	}
	names := map[string]bool{}
	for _, r := range mrows {
		names[r.Name] = true
	}
	if !names["from-master"] || !names["from-tx"] || names["from-replica"] {
		t.Fatalf("master should contain writes only, got %+v", names)
	}
}

// TestOpenMySQLCluster_RejectsReplicaPoolSettings 钉住 #deep-1222：Replicas[i]
// 的池字段被 dbresolver 静默忽略（构造成功但不生效），现在构造期 fail-fast，
// 错误点名 replica[i] 与不支持字段（不拨号）。
func TestOpenMySQLCluster_RejectsReplicaPoolSettings(t *testing.T) {
	valid := MySQLConfig{Host: "127.0.0.1", Port: 3306, User: "u", DBName: "db"}
	cases := []struct {
		name      string
		mutate    func(*MySQLConfig)
		wantField string
	}{
		{"max_open_conns", func(r *MySQLConfig) { r.MaxOpenConns = 10 }, "MaxOpenConns"},
		{"max_idle_conns", func(r *MySQLConfig) { r.MaxIdleConns = 5 }, "MaxIdleConns"},
		{"conn_max_life_min", func(r *MySQLConfig) { r.ConnMaxLifeMin = 30 }, "ConnMaxLifeMin"},
		{"conn_max_life_negative", func(r *MySQLConfig) { r.ConnMaxLifeMin = -1 }, "ConnMaxLifeMin"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			replica := valid
			tc.mutate(&replica)
			_, err := OpenMySQLCluster(MySQLClusterConfig{
				Master:   valid,
				Replicas: []MySQLConfig{valid, replica},
			})
			if err == nil {
				t.Fatal("replica 池字段应构造期 fail-fast，不能静默忽略")
			}
			for _, want := range []string{"replica[1]", tc.wantField, "unsupported pool field"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("错误应包含 %q, got: %v", want, err)
				}
			}
		})
	}
}
