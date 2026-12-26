package migrate

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/go-sql-driver/mysql"
	"github.com/oekit/gormx"
	bizerrors "github.com/oekit/pkg/errors"
	"gorm.io/gorm"
)

// splitCases 固化 SplitStatements 的切分规则（与既有消费方 DdlService.splitStatements 同规则）。
func TestSplitStatements(t *testing.T) {
	cases := []struct {
		name    string
		in      string
		opts    []SplitOption
		wantN   int
		wantHas []string
	}{
		{"两句", "CREATE TABLE a (id INT);\nINSERT INTO a VALUES (1);\n", nil, 2, []string{"CREATE TABLE a", "INSERT INTO a"}},
		{"注释剥离", "-- 建表\nCREATE TABLE a (id INT);\n", nil, 1, []string{"CREATE TABLE"}},
		{"块注释剥离", "/* header */ CREATE TABLE a (id INT);\n", nil, 1, []string{"CREATE TABLE"}},
		{"引号内分号", "INSERT INTO a VALUES ('x;y');\n", nil, 1, []string{"x;y"}},
		{"反引号", "CREATE TABLE `t;x` (id INT);\n", nil, 1, []string{"`t;x`"}},
		{"转义引号 MySQL 方言", "INSERT INTO a VALUES ('it\\'s');\n", []SplitOption{WithDialect("mysql")}, 1, []string{"it\\'s"}},
		{"PG 标准串尾反斜杠", "INSERT INTO t(a) VALUES ('C:\\');\nCREATE INDEX idx_a ON t(a);\n", nil, 2, []string{"'C:\\'", "CREATE INDEX idx_a"}},
		{"尾部无分号", "CREATE TABLE a (id INT)", nil, 1, []string{"CREATE TABLE"}},
		{"空语句丢弃", ";\n;\nCREATE TABLE a (id INT);\n", nil, 1, []string{"CREATE TABLE"}},
	}
	for _, c := range cases {
		got, serr := SplitStatements(c.in, c.opts...)
		if serr != nil {
			t.Fatalf("SplitStatements: %v", serr)
		}
		if len(got) != c.wantN {
			t.Fatalf("%s: SplitStatements() got %d stmts, want %d: %#v", c.name, len(got), c.wantN, got)
		}
		for _, want := range c.wantHas {
			found := false
			for _, s := range got {
				if strings.Contains(s, want) {
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("%s: no stmt contains %q: %#v", c.name, want, got)
			}
		}
	}
}

// TestSplitStatementsDialect 回归（#417）：PG 标准串（standard_conforming_strings=on）
// 里的尾反斜杠 `'C:\'` 闭引号必须正常闭合，后续语句不得被吞并；MySQL
// 方言仍按反斜杠转义；两种口径下未闭合引号一律 fail-closed 返回 error。
func TestSplitStatementsDialect(t *testing.T) {
	pgScript := "INSERT INTO t(a) VALUES ('C:\\');\n" +
		"CREATE INDEX idx_a ON t(a);\n" +
		"CREATE INDEX idx_b ON t(b);\n"
	for _, tc := range []struct {
		name string
		opts []SplitOption
	}{
		{"缺省标准 SQL 口径", nil},
		{"显式 postgre 方言", []SplitOption{WithDialect("postgre")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stmts, err := SplitStatements(pgScript, tc.opts...)
			if err != nil {
				t.Fatalf("SplitStatements: %v", err)
			}
			if len(stmts) != 3 {
				t.Fatalf("got %d statements, want 3: %q", len(stmts), stmts)
			}
			if strings.Contains(stmts[0], "CREATE INDEX") {
				t.Errorf("首语句吞并了后续 DDL: %q", stmts[0])
			}
		})
	}

	// MySQL 方言：反斜杠转义引号仍生效（内嵌引号不闭合）。
	mysqlScript := "INSERT INTO a VALUES ('it\\'s');\nSELECT 1;\n"
	stmts, err := SplitStatements(mysqlScript, WithDialect("mysql"))
	if err != nil {
		t.Fatalf("SplitStatements mysql: %v", err)
	}
	if len(stmts) != 2 || !strings.Contains(stmts[0], "it\\'s") {
		t.Errorf("mysql 方言转义引号切分错: %q", stmts)
	}

	// 未闭合引号 fail-closed（不再静默吞并到文件尾）。
	if _, err := SplitStatements("INSERT INTO t VALUES ('oops);"); err == nil {
		t.Error("标准口径未闭合引号应返回 error")
	}
	if _, err := SplitStatements("INSERT INTO t VALUES ('oops\\');", WithDialect("mysql")); err == nil {
		t.Error("mysql 口径尾反斜杠转义闭引号（未闭合）应返回 error")
	}
}

// TestRunContextPostgresTargetTrailingBackslash 回归（#417）：RunContext 按
// Options.Target 把方言传给 SplitStatements——postgre 目标下含 `'C:\'` 的
// 脚本三条语句都执行，不会合并成一条语法错语句。
func TestRunContextPostgresTargetTrailingBackslash(t *testing.T) {
	db := openMigrateTestDB(t)
	fsys := fstest.MapFS{
		"ddl/postgre/01.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE pg_bs (a TEXT);\n" +
				"INSERT INTO pg_bs(a) VALUES ('C:\\');\n" +
				"CREATE INDEX idx_pg_bs ON pg_bs(a);\n")},
	}
	if err := RunContext(context.Background(), db, Options{
		Target:  "postgre",
		Install: []string{"01.sql"},
		FS:      fsys,
		Root:    "ddl",
	}); err != nil {
		t.Fatalf("RunContext(postgre 尾反斜杠脚本): %v", err)
	}
	var v string
	if err := db.Raw("SELECT a FROM pg_bs").Scan(&v).Error; err != nil {
		t.Fatalf("读回插入行: %v", err)
	}
	if v != "C:\\" {
		t.Errorf("a=%q, want %q", v, "C:\\")
	}
}

func TestIsIgnorableError(t *testing.T) {
	ignorable := []string{
		"Error 1060: Duplicate column name 'c'",
		"Error 1061: Duplicate key name 'i'",
		"Error 1091: check that column/key exists",
		"Error 1091: Unknown index 'i'",
		"Error 1050: Table 't' already exists",
		`ERROR: relation "a" already exists (SQLSTATE 42P07)`,
		"duplicate table",
		"already been created",
	}
	for _, msg := range ignorable {
		if !IsIgnorableError(errString(msg)) {
			t.Fatalf("IsIgnorableError(%q) = false, want true", msg)
		}
	}
	fatal := []string{
		// 唯一键冲突不再由语句无关的 IsIgnorableError 放行（仅显式幂等 INSERT
		// 经语句级分派才可跳过）。
		"Error 1062: Duplicate entry 'x' for key 'uk'",
		"duplicate entry",
		"duplicate key value violates unique constraint",
		"UNIQUE constraint failed: t.email",
		"syntax error near 'x'",
		"connection refused",
		"Access denied for user",
	}
	for _, msg := range fatal {
		if IsIgnorableError(errString(msg)) {
			t.Fatalf("IsIgnorableError(%q) = true, want false", msg)
		}
	}
}

// TestIsIgnorableStatementError 语句类型分派：DDL 重复对象码可跳过；唯一键
// 冲突仅显式幂等 INSERT 放行，普通 INSERT/UPDATE/DELETE 与 DDL 上的唯一
// 冲突一律失败。
func TestIsIgnorableStatementError(t *testing.T) {
	mysqlDup := func() error { return &mysql.MySQLError{Number: 1062, Message: "Duplicate entry 'x' for key 'uk'"} }
	pgDup := func() error {
		return &fakePgError{code: "23505", msg: "duplicate key value violates unique constraint"}
	}
	cases := []struct {
		name string
		stmt string
		err  error
		want bool
	}{
		{"DDL CREATE 重复表 PG", "CREATE TABLE t (id INT)", &fakePgError{code: "42P07", msg: "lokalisierte Meldung"}, true},
		{"DDL CREATE 重复表 MySQL", "CREATE TABLE t (id INT)", &mysql.MySQLError{Number: 1050, Message: "lokalisierte Meldung"}, true},
		{"DDL ALTER 重复列 PG", "ALTER TABLE t ADD COLUMN c INT", &fakePgError{code: "42701", msg: "lokalisierte Meldung"}, true},
		{"DDL DROP 缺表 PG", "DROP TABLE t", &fakePgError{code: "42P01", msg: "lokalisierte Meldung"}, true},
		{"DDL ALTER 缺索引 MySQL", "ALTER TABLE t DROP INDEX i", &mysql.MySQLError{Number: 1091, Message: "lokalisierte Meldung"}, true},
		{"DDL CREATE UNIQUE INDEX 撞唯一冲突 PG 失败", "CREATE UNIQUE INDEX uk ON t (email)", &fakePgError{code: "23505", msg: "lokalisierte Meldung"}, false},
		{"DDL CREATE UNIQUE INDEX 撞唯一冲突 MySQL 失败", "CREATE UNIQUE INDEX uk ON t (email)", &mysql.MySQLError{Number: 1062, Message: "lokalisierte Meldung"}, false},
		{"DDL 语法错失败", "CREATE TABLE t", &fakePgError{code: "42601", msg: "syntax error"}, false},
		{"INSERT IGNORE MySQL 唯一冲突放行", "INSERT IGNORE INTO t (email) VALUES ('a')", mysqlDup(), true},
		{"INSERT OR IGNORE SQLite 唯一冲突放行", "INSERT OR IGNORE INTO t (email) VALUES ('a')", errors.New("UNIQUE constraint failed: t.email"), true},
		{"INSERT ON CONFLICT PG 唯一冲突放行", "INSERT INTO t (email) VALUES ('a') ON CONFLICT DO NOTHING", pgDup(), true},
		{"INSERT ON DUPLICATE KEY UPDATE MySQL 唯一冲突放行", "INSERT INTO t (email) VALUES ('a') ON DUPLICATE KEY UPDATE email = VALUES(email)", mysqlDup(), true},
		{"前导注释不影响幂等 INSERT 判定", "-- 幂等插入\nINSERT IGNORE INTO t (email) VALUES ('a')", mysqlDup(), true},
		{"普通 INSERT PG 唯一冲突失败", "INSERT INTO t (email) VALUES ('a')", pgDup(), false},
		{"普通 INSERT MySQL 唯一冲突失败", "INSERT INTO t (email) VALUES ('a')", mysqlDup(), false},
		{"普通 INSERT 字面量含 ON CONFLICT 不放行", "INSERT INTO t (note) VALUES ('ON CONFLICT DO NOTHING')", pgDup(), false},
		{"UPDATE PG 唯一冲突失败", "UPDATE t SET email = 'a' WHERE id = 2", pgDup(), false},
		{"UPDATE MySQL 唯一冲突失败", "UPDATE t SET email = 'a' WHERE id = 2", mysqlDup(), false},
		{"DELETE PG 唯一冲突失败", "DELETE FROM t WHERE id = 1", pgDup(), false},
		{"DELETE MySQL 唯一冲突失败", "DELETE FROM t WHERE id = 1", mysqlDup(), false},
		{"UPDATE 遇 DDL 类文案也不跳过", "UPDATE t SET note = 'x'", errors.New("duplicate column name: note"), false},
		{"幂等 INSERT 遇非唯一错误仍失败", "INSERT IGNORE INTO t (email) VALUES ('a')", &fakePgError{code: "42501", msg: "permission denied"}, false},
		{"nil 错误", "CREATE TABLE t (id INT)", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isIgnorableStatementError(tc.stmt, tc.err); got != tc.want {
				t.Fatalf("isIgnorableStatementError(%q, %v) = %v, want %v", tc.stmt, tc.err, got, tc.want)
			}
		})
	}
}

type errString string

func (e errString) Error() string { return string(e) }

// testFS 构造「单层平铺清单 + 按 Target 选目录」的脚本源。
func testFS() fstest.MapFS {
	return fstest.MapFS{
		"ddl/mysql/01-install.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE t_a (id INT PRIMARY KEY);\n" +
				"INSERT INTO t_a VALUES (1);\n")},
		"ddl/postgre/01-install.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE t_a (id INT PRIMARY KEY);\n" +
				"INSERT INTO t_a VALUES (1);\n")},
		"ddl/mysql/02-upgrade.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE t_a (id INT PRIMARY KEY);\n" + // 幂等重复建表
				"ALTER TABLE t_a ADD COLUMN c1 INT;\n" +
				"ALTER TABLE t_a ADD COLUMN c1 INT;\n" + // c1 已存在 ⇒ 幂等跳过
				"INSERT INTO t_a (id) VALUES (2);\n")},
		"ddl/postgre/02-upgrade.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE t_a (id INT PRIMARY KEY);\n" +
				"ALTER TABLE t_a ADD c1 INT;\n" +
				"ALTER TABLE t_a ADD c1 INT;\n" + // PG 幂等跳过
				"INSERT INTO t_a (id) VALUES (2);\n")},
	}
}

// Run 的端到端形态：install → upgrade 全量执行；幂等错误跳过；多列 ALTER 拆分。
func TestRunExecutesInstallAndUpgrade(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "mysql",
		Install: []string{"01-install.sql"},
		Upgrade: []string{"02-upgrade.sql"},
		FS:      testFS(),
		Root:    "ddl",
	}
	if err := RunContext(context.Background(), db, opts); err != nil {
		t.Fatalf("RunContext() error = %v", err)
	}
	// 全部列都要在：升级语义 = 「幂等跳过不误删、数据完整」
	for _, col := range []string{"id", "c1"} {
		var n int
		if err := db.Raw("SELECT COUNT(" + col + ") FROM t_a").Scan(&n).Error; err != nil {
			t.Fatalf("check col %s: %v", col, err)
		}
	}
	var rows int
	if err := db.Raw("SELECT COUNT(*) FROM t_a").Scan(&rows).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	if rows != 2 {
		t.Fatalf("t_a rows = %d, want 2", rows)
	}
}

// Target 选目录：同一份清单，postgre 目录的脚本只命中 postgre Target。
func TestRunSelectsTargetDir(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "postgre",
		Install: []string{"01-install.sql"},
		FS:      testFS(),
		Root:    "ddl",
	}
	if err := RunContext(context.Background(), db, opts); err != nil {
		t.Fatalf("RunContext() error = %v", err)
	}
}

// embed.FS 形态的消费方：Root="" 或 "."（路径前缀）都不得误报缺文件——
// fs.ValidPath 拒绝 "./mysql/x"，必须经 path.Join 归一。
func TestRunRootVariants(t *testing.T) {
	flatFS := fstest.MapFS{
		"mysql/01-install.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t_root (id INT PRIMARY KEY);\n")},
	}
	for _, root := range []string{"", "."} {
		db := openMigrateTestDB(t)
		opts := Options{
			Target:  "mysql",
			Install: []string{"01-install.sql"},
			FS:      flatFS,
			Root:    root,
		}
		if err := RunContext(context.Background(), db, opts); err != nil {
			t.Fatalf("RunContext(Root=%q) error = %v", root, err)
		}
	}
}

// 缺脚本文件必须显式报错（清单与目录内容失配是部署错误，静默跳过=漂移）。
func TestRunMissingScriptFails(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "mysql",
		Install: []string{"missing.sql"},
		FS:      testFS(),
		Root:    "ddl",
	}
	if err := RunContext(context.Background(), db, opts); err == nil {
		t.Fatal("RunContext() with missing script must fail")
	}
}

// 不可忽略错误必须显式报错并携带语句上下文。
func TestRunFatalErrorFails(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "mysql",
		Install: []string{"bad.sql"},
		FS: fstest.MapFS{
			"ddl/mysql/bad.sql": &fstest.MapFile{Data: []byte("CREATE TABLE t_a (id INT PRIMARY KEY);\nTHIS IS NOT SQL;\n")},
		},
		Root: "ddl",
	}
	err := RunContext(context.Background(), db, opts)
	if err == nil {
		t.Fatal("RunContext() with invalid SQL must fail")
	}
	if !strings.Contains(err.Error(), "bad.sql") {
		t.Fatalf("error must carry script path, got: %v", err)
	}
}

// fakePgError 按 *pgconn.PgError 的公开形状镜像：SQLState() 方法（pgconn 的
// 错误码经该方法暴露，局部接口断言正是锚定它）。文案用非英语（模拟 PG
// lc_messages 本地化后英文兜底 needles 全部失配的形态），断言只有类型化
// 路径能命中。
type fakePgError struct{ code, msg string }

func (e *fakePgError) Error() string    { return "FEHLER: " + e.msg + " (SQLSTATE " + e.code + ")" }
func (e *fakePgError) SQLState() string { return e.code }

// TestIsIgnorableError_MySQLTypedPath 真值面（#96）：真实 *mysql.MySQLError
// （go-sql-driver 已在本模块依赖图内，测试直接构造驱动错误值，无需服务器）。
// Message 用非英文模拟文案漂移（驱动升级/本地化/proxy 改写）——文案兜底
// needles 全部失配，命中的只能是类型化的 Number 字段路径。
func TestIsIgnorableError_MySQLTypedPath(t *testing.T) {
	ignorableDDL := []uint16{1050, 1060, 1061, 1091}
	for _, n := range ignorableDDL {
		err := &mysql.MySQLError{Number: n, Message: "lokalisierte Fehlermeldung"}
		if !IsIgnorableError(err) {
			t.Errorf("MySQL DDL 错误号 %d 应经类型化路径判为可忽略", n)
		}
	}
	// 1062 是唯一键冲突：语句无关面不再放行（仅显式幂等 INSERT 可跳过）。
	dup := &mysql.MySQLError{Number: 1062, Message: "lokalisierte Fehlermeldung"}
	if IsIgnorableError(dup) {
		t.Error("MySQL 1062 不应再由 IsIgnorableError 无条件下放行")
	}
	if !isIgnorableStatementError("INSERT IGNORE INTO t (id) VALUES (1)", dup) {
		t.Error("显式幂等 INSERT 上的 MySQL 1062 应判为可忽略")
	}
	if isIgnorableStatementError("UPDATE t SET id = 1 WHERE id = 2", dup) {
		t.Error("UPDATE 上的 MySQL 1062 必须判为致命")
	}
	// 负例：致命错误号不得因文案巧合被放过（数字不匹配任何 needle）
	for _, n := range []uint16{1064 /*syntax*/, 1146 /*no table*/, 1045 /*access denied*/} {
		if IsIgnorableError(&mysql.MySQLError{Number: n, Message: "schwerer Fehler"}) {
			t.Errorf("MySQL 错误号 %d 不应判为可忽略", n)
		}
	}
	// 错误链穿透：gorm/调用方的 %w 包装层
	wrappedDDL := bizerrors.Wrapf(&mysql.MySQLError{Number: 1050, Message: "x"}, "exec ddl")
	if !IsIgnorableError(wrappedDDL) {
		t.Error("errors 链上的 DDL *MySQLError 应被命中")
	}
	wrappedDup := bizerrors.Wrapf(&mysql.MySQLError{Number: 1062, Message: "x"}, "exec dml")
	if !isIgnorableStatementError("INSERT IGNORE INTO t (id) VALUES (1)", wrappedDup) {
		t.Error("errors 链上的幂等 INSERT 1062 应被语句级判定命中")
	}
}

// TestIsIgnorableError_PGTypedPath PG SQLSTATE 类型化路径（#96）：
// 白名单码全命中、非白名单码（语法错/外键/权限）不误判。
func TestIsIgnorableError_PGTypedPath(t *testing.T) {
	for _, code := range []string{"42P07", "42P01", "42701", "42710"} {
		if !IsIgnorableError(&fakePgError{code: code, msg: "lokalisierte Meldung"}) {
			t.Errorf("PG DDL SQLSTATE %s 应经类型化路径判为可忽略", code)
		}
	}
	// 23505 是唯一键冲突：语句无关面不再放行（仅显式幂等 INSERT 可跳过）。
	dup := &fakePgError{code: "23505", msg: "lokalisierte Meldung"}
	if IsIgnorableError(dup) {
		t.Error("SQLSTATE 23505 不应再由 IsIgnorableError 无条件下放行")
	}
	if !isIgnorableStatementError("INSERT INTO t (id) VALUES (1) ON CONFLICT DO NOTHING", dup) {
		t.Error("显式幂等 INSERT 上的 SQLSTATE 23505 应判为可忽略")
	}
	if isIgnorableStatementError("DELETE FROM t WHERE id = 1", dup) {
		t.Error("DELETE 上的 SQLSTATE 23505 必须判为致命")
	}
	for _, code := range []string{"42601" /*syntax*/, "23503" /*fk*/, "42501" /*priv*/} {
		if IsIgnorableError(&fakePgError{code: code, msg: "schwerer Fehler"}) {
			t.Errorf("SQLSTATE %s 不应判为可忽略", code)
		}
	}
	// 包装链穿透
	wrappedDDL := bizerrors.Wrapf(&fakePgError{code: "42P07", msg: "x"}, "migrate")
	if !IsIgnorableError(wrappedDDL) {
		t.Error("errors 链上的 SQLStater 应被命中")
	}
	wrappedDup := bizerrors.Wrapf(&fakePgError{code: "23505", msg: "x"}, "migrate")
	if !isIgnorableStatementError("INSERT IGNORE INTO t (id) VALUES (1)", wrappedDup) {
		t.Error("errors 链上的幂等 INSERT 23505 应被语句级判定命中")
	}
}

// TestIsIgnorableError_TypedMissDoesNotLeakIntoText 类型未命中时不得提前
// 返回 false 绕过文案兜底——兜底是最后防线（sqlite 文案等仍依赖它）。
func TestIsIgnorableError_TypedMissDoesNotLeakIntoText(t *testing.T) {
	// 实现了 SQLState() 但码不在白名单，同时文案命中 needle：
	// 兜底必须仍然生效。
	err := &fakePgError{code: "99999", msg: "relation already exists (hypothetical)"}
	if !IsIgnorableError(err) {
		t.Error("类型化未命中不应吞掉文案兜底")
	}
}

// TestRunDataUniqueConflictSemantics 端到端（sqlite）：数据语句唯一冲突
// 不再被一律跳过——UPDATE/普通 INSERT 撞唯一键必须失败并保留原数据；显式
// 幂等 INSERT 上的唯一冲突仍按语句级分派放行。
func TestRunDataUniqueConflictSemantics(t *testing.T) {
	setup := func(t *testing.T) *gorm.DB {
		t.Helper()
		db := openMigrateTestDB(t)
		install := fstest.MapFS{"ddl/mysql/setup.sql": &fstest.MapFile{Data: []byte(
			"CREATE TABLE t_uniq (id INTEGER PRIMARY KEY, email TEXT NOT NULL UNIQUE);\n" +
				"INSERT INTO t_uniq (id, email) VALUES (1, 'a@e.com'), (2, 'b@e.com');\n")}}
		if err := RunContext(context.Background(), db, Options{
			Target: "mysql", Install: []string{"setup.sql"}, FS: install, Root: "ddl",
		}); err != nil {
			t.Fatalf("setup: %v", err)
		}
		return db
	}
	runStmt := func(t *testing.T, db *gorm.DB, stmt string) error {
		t.Helper()
		fsys := fstest.MapFS{"ddl/mysql/stmt.sql": &fstest.MapFile{Data: []byte(stmt + ";")}}
		return RunContext(context.Background(), db, Options{
			Target: "mysql", Install: []string{"stmt.sql"}, FS: fsys, Root: "ddl",
		})
	}

	t.Run("UPDATE 唯一冲突失败", func(t *testing.T) {
		db := setup(t)
		err := runStmt(t, db, "UPDATE t_uniq SET email = 'a@e.com' WHERE id = 2")
		if err == nil {
			t.Fatal("UPDATE 撞唯一键必须失败（不得静默跳过）")
		}
		var email string
		if qerr := db.Raw("SELECT email FROM t_uniq WHERE id = 2").Scan(&email).Error; qerr != nil {
			t.Fatal(qerr)
		}
		if email != "b@e.com" {
			t.Fatalf("UPDATE 失败后原数据应保持不变, got %q", email)
		}
	})

	t.Run("普通 INSERT 唯一冲突失败", func(t *testing.T) {
		db := setup(t)
		err := runStmt(t, db, "INSERT INTO t_uniq (id, email) VALUES (3, 'a@e.com')")
		if err == nil {
			t.Fatal("普通 INSERT 撞唯一键必须失败（仅显式幂等 INSERT 放行）")
		}
		var count int64
		if qerr := db.Raw("SELECT COUNT(*) FROM t_uniq").Scan(&count).Error; qerr != nil {
			t.Fatal(qerr)
		}
		if count != 2 {
			t.Fatalf("失败 INSERT 不应落库, rows=%d", count)
		}
	})

	t.Run("显式幂等 INSERT 唯一冲突放行", func(t *testing.T) {
		db := setup(t)
		// 冲突目标是 id，但唯一冲突发生在 email：SQLite 仍报 UNIQUE constraint
		// failed；语句显式带 ON CONFLICT 属幂等 INSERT，按分派跳过。
		err := runStmt(t, db, "INSERT INTO t_uniq (id, email) VALUES (3, 'a@e.com') ON CONFLICT(id) DO NOTHING")
		if err != nil {
			t.Fatalf("显式幂等 INSERT 的唯一冲突应跳过, got %v", err)
		}
		var count int64
		if qerr := db.Raw("SELECT COUNT(*) FROM t_uniq").Scan(&count).Error; qerr != nil {
			t.Fatal(qerr)
		}
		if count != 2 {
			t.Fatalf("跳过后不应新增行, rows=%d", count)
		}
	})
}

// captureMigrateLog 重定向标准库 log 输出（logx Delegating 缺省后端），
// 捕获 migrate 的 WARN 文案做断言。
func captureMigrateLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	buf := &bytes.Buffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// TestRunDelimiterScriptWarnsRootCause（#104）：DELIMITER 脚本超出切分器
// 能力（过程体分号被逐条拆出、必然语法报错）。fail-loud 之前必须先打
// WARN 指明根因——否则消费方看到的是过程体第一句的语法错误，不会指向
// 切分器局限。
func TestRunDelimiterScriptWarnsRootCause(t *testing.T) {
	db := openMigrateTestDB(t)
	buf := captureMigrateLog(t)

	script := "DELIMITER $$\n" +
		"CREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END$$\n" +
		"DELIMITER ;\n"
	opts := Options{
		Target:  "mysql",
		Install: []string{"proc.sql"},
		FS:      fstest.MapFS{"ddl/mysql/proc.sql": &fstest.MapFile{Data: []byte(script)}},
		Root:    "ddl",
	}
	// sqlite 下碎片执行报语法错误是预期（fail-loud）；断言的是 WARN 根因
	// 提示先于/伴随失败出现。
	_ = RunContext(context.Background(), db, opts)
	if !strings.Contains(buf.String(), "DELIMITER") || !strings.Contains(buf.String(), "不支持 DELIMITER") {
		t.Errorf("DELIMITER 脚本应打根因 WARN, got: %q", buf.String())
	}
	if !strings.Contains(buf.String(), "proc.sql") {
		t.Errorf("WARN 应携带脚本路径, got: %q", buf.String())
	}
}

// TestSplitStatementsDelimiterNoStateMachine 固化当前行为（#104 文档口径）：
// DELIMITER 指令不切状态，过程体分号被当作语句终止符——这是声明出的局限，
// 不是隐性契约；将来若实现状态机，本用例应同步改写。
func TestSplitStatementsDelimiterNoStateMachine(t *testing.T) {
	script := "DELIMITER $$\nCREATE PROCEDURE p() BEGIN SELECT 1; SELECT 2; END$$\nDELIMITER ;\n"
	got, serr := SplitStatements(script)
	if serr != nil {
		t.Fatalf("SplitStatements: %v", serr)
	}
	if len(got) < 3 {
		t.Fatalf("无状态机时过程体应被分号切碎（当前声明行为）, got %#v", got)
	}
	first := strings.Fields(strings.TrimSpace(got[0]))
	if len(first) == 0 || !strings.EqualFold(first[0], "DELIMITER") {
		t.Errorf("首条碎片应以 DELIMITER 开头, got %#v", got[0])
	}
}

// ---- #164：execSplitAlters 的非 ADD 守卫（head 也入守卫） ----

// TestExecSplitAlters_HeadClauseNotRideAlong 回归（#164）：head（首个 ADD
// 之前）的非 ADD 子句不得携带进 ADD 条目的拆分语句。旧实现守卫只查 parts
// 不查 head——携带 head 的拆分语句整条原子失败、被 IsIgnorableError 静默
// continue ⇒ 要加的列全被吞掉，execSplitAlters 却返回 (true, nil) 报
// 「已拆分执行」（迁移绿、schema 永久缺列）。
// 修复后 head 子句逐条**单独先执行**（失败 ignorable 跳过），ADD 条目裸拆。
func TestExecSplitAlters_HeadClauseNotRideAlong(t *testing.T) {
	db := openMigrateTestDB(t)
	if err := db.Exec("CREATE TABLE t64 (c INT, b INT)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	// head = RENAME COLUMN c TO b：目标名 b 已存在 ⇒ 单独执行报
	// "duplicate column name: b"（ignorable），不得连坐 ADD 条目
	stmt := "ALTER TABLE t64 RENAME COLUMN c TO b, ADD COLUMN a1 INT, ADD COLUMN a2 INT"
	ok, err := execSplitAlters(context.Background(), db, stmt)
	if !ok || err != nil {
		t.Fatalf("execSplitAlters = (%v, %v), want (true, nil)", ok, err)
	}
	// 要加的列必须落库（修复前 head 连坐 ⇒ a1、a2 被静默吞掉）
	for _, col := range []string{"a1", "a2"} {
		var n int
		if err := db.Raw("SELECT COUNT(" + col + ") FROM t64").Scan(&n).Error; err != nil {
			t.Fatalf("列 %s 未加上（#164 复发：head 的 ignorable 失败吞掉 ADD 条目）：%v", col, err)
		}
	}
	// head 子句 ignorable 失败 ⇒ 只跳过它自己（c 列名不变、b 列不被改名）
	var n int
	if err := db.Raw("SELECT COUNT(c) FROM t64").Scan(&n).Error; err != nil {
		t.Fatalf("head 子句 ignorable 失败应跳过、c 列应仍在：%v", err)
	}
}

// TestExecSplitAlters_HeadClauseExecutesFirst head 子句单独先执行的正向面：
// head 非 ADD 子句自身可执行时照常生效，ADD 条目随后落库（与旧行为的差异：
// 旧实现把 head 拼进每条拆分语句 ⇒ sqlite 下直接语法错、MySQL 下 head 失败
// 连坐）。
func TestExecSplitAlters_HeadClauseExecutesFirst(t *testing.T) {
	db := openMigrateTestDB(t)
	if err := db.Exec("CREATE TABLE t64b (c INT, x INT)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	stmt := "ALTER TABLE t64b DROP COLUMN c, ADD COLUMN a1 INT, ADD COLUMN a2 INT"
	ok, err := execSplitAlters(context.Background(), db, stmt)
	if !ok || err != nil {
		t.Fatalf("execSplitAlters = (%v, %v), want (true, nil)", ok, err)
	}
	var n int
	if err := db.Raw("SELECT COUNT(c) FROM t64b").Scan(&n).Error; err == nil {
		t.Error("head 子句 DROP COLUMN c 应已执行（c 列应已删除）")
	}
	for _, col := range []string{"a1", "a2"} {
		if err := db.Raw("SELECT COUNT(" + col + ") FROM t64b").Scan(&n).Error; err != nil {
			t.Fatalf("列 %s 未加上：%v", col, err)
		}
	}
}

// TestExecSplitAlters_MultiAddBareSplit 基线钉住：纯多列 ADD 的拆分行为不变
// （每条 ADD 一个 ALTER，全部落库）。
func TestExecSplitAlters_MultiAddBareSplit(t *testing.T) {
	db := openMigrateTestDB(t)
	if err := db.Exec("CREATE TABLE t64c (x INT)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	ok, err := execSplitAlters(context.Background(), db, "ALTER TABLE t64c ADD COLUMN a1 INT, ADD COLUMN a2 INT")
	if !ok || err != nil {
		t.Fatalf("execSplitAlters = (%v, %v), want (true, nil)", ok, err)
	}
	var n int
	for _, col := range []string{"a1", "a2"} {
		if err := db.Raw("SELECT COUNT(" + col + ") FROM t64c").Scan(&n).Error; err != nil {
			t.Fatalf("列 %s 未加上：%v", col, err)
		}
	}
}

// TestExecSplitAlters_TailNonAddGuard tail 守卫契约不变：ADD 条目**之间**
// 混入非 ADD 子句时不做拆分（返回 false，走整条语句的幂等跳过路径）。
// 顺带收紧为「守卫命中即零执行」：旧实现在守卫命中前已逐条执行了前面的
// ADD 条目（返回 false 却已落库，与「不做拆分」自相矛盾）。
func TestExecSplitAlters_TailNonAddGuard(t *testing.T) {
	db := openMigrateTestDB(t)
	if err := db.Exec("CREATE TABLE t64d (c INT, x INT)").Error; err != nil {
		t.Fatalf("create: %v", err)
	}
	ok, err := execSplitAlters(context.Background(), db, "ALTER TABLE t64d ADD COLUMN a1 INT, RENAME COLUMN c TO x")
	if ok || err != nil {
		t.Fatalf("tail 混入非 ADD 子句应拒绝拆分，got (%v, %v)", ok, err)
	}
	var n int
	if err := db.Raw("SELECT COUNT(a1) FROM t64d").Scan(&n).Error; err == nil {
		t.Error("不做拆分时不应执行任何子句")
	}
}

// TestSplitAlterTable 形状识别面：前缀/表名/子句切分，识别失败一律 ok=false
// （存疑不拆）。
func TestSplitAlterTable(t *testing.T) {
	cases := []struct {
		name      string
		in        string
		wantOK    bool
		wantPfx   string
		wantN     int
		wantFirst string
	}{
		{"裸表名", "ALTER TABLE t ADD COLUMN a INT, ADD COLUMN b INT", true, "ALTER TABLE t", 2, "ADD COLUMN a INT"},
		{"反引号表名", "ALTER TABLE `my,t` ADD COLUMN a INT, ADD COLUMN b INT", true, "ALTER TABLE `my,t`", 2, "ADD COLUMN a INT"},
		{"PG ONLY", "alter table only t drop index x, add column a int", true, "alter table only t", 2, "drop index x"},
		{"IF EXISTS", "ALTER TABLE IF EXISTS t DROP INDEX x, ADD COLUMN a INT", true, "ALTER TABLE IF EXISTS t", 2, "DROP INDEX x"},
		{"非 ALTER", "CREATE TABLE t (id INT)", false, "", 0, ""},
		{"引号未闭合", "ALTER TABLE `t ADD COLUMN a INT", false, "", 0, ""},
		{"缺表名", "ALTER TABLE", false, "", 0, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pfx, clauses, ok := splitAlterTable(c.in)
			if ok != c.wantOK {
				t.Fatalf("ok = %v, want %v", ok, c.wantOK)
			}
			if !ok {
				return
			}
			if pfx != c.wantPfx {
				t.Errorf("prefix = %q, want %q", pfx, c.wantPfx)
			}
			if len(clauses) != c.wantN {
				t.Fatalf("clauses = %#v, want %d 条", clauses, c.wantN)
			}
			if clauses[0] != c.wantFirst {
				t.Errorf("clauses[0] = %q, want %q", clauses[0], c.wantFirst)
			}
		})
	}
}

// ---- #98：LockKey 组合口（多副本 DDL 串行化） ----

// TestRunLockKeyEmptyNoLock 空 LockKey = 缺省行为不变：不加锁、脚本照常执行。
func TestRunLockKeyEmptyNoLock(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "mysql",
		Install: []string{"01-install.sql"},
		FS:      testFS(),
		Root:    "ddl",
	}
	if err := RunContext(context.Background(), db, opts); err != nil {
		t.Fatalf("RunContext() error = %v", err)
	}
}

// TestRunLockKeyUnsupportedDialectFailClosed 方言不支持会话级咨询锁
// （sqlite）时 LockKey 必须显式报错——不静默降级为无锁执行（调用方要的
// 是互斥，静默无锁比报错危险得多；与 RunWithAdvisoryLock 方言策略对齐）。
func TestRunLockKeyUnsupportedDialectFailClosed(t *testing.T) {
	db := openMigrateTestDB(t)
	opts := Options{
		Target:  "mysql",
		Install: []string{"01-install.sql"},
		FS:      testFS(),
		Root:    "ddl",
		LockKey: "mydb+ddl-manifest",
	}
	err := RunContext(context.Background(), db, opts)
	if !errors.Is(err, gormx.ErrAdvisoryLockUnsupported) {
		t.Fatalf("sqlite + LockKey 应报 ErrAdvisoryLockUnsupported, got: %v", err)
	}
	// fail-closed：拿锁失败（未执行）时不得执行任何脚本
	var rows int
	if qerr := db.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='t_a'").Scan(&rows).Error; qerr != nil {
		t.Fatalf("probe sqlite_master: %v", qerr)
	}
	if rows != 0 {
		t.Error("锁未拿到时不应执行任何 DDL（fail-closed 被击穿）")
	}
}

// TestLockKeyIntDeterministic 键折叠的确定性契约：同一字符串跨副本必须
// 得到同一 int64（互斥成立的前提）；不同字符串应得到不同键。
func TestLockKeyIntDeterministic(t *testing.T) {
	first, second := lockKeyInt("mydb+ddl"), lockKeyInt("mydb+ddl")
	if first != second {
		t.Fatal("同一锁键折叠结果必须一致（跨副本互斥的前提）")
	}
	other := lockKeyInt("otherdb+ddl")
	if first == other {
		t.Fatal("不同锁键折叠到同一 int64（碰撞，口径失效）")
	}
}
