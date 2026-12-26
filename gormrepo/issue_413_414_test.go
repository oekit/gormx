package gormrepo

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/oekit/gormx/crud"
	"github.com/oekit/pkg/pagination"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"
)

// exprTestRow 覆盖 #413（组内 ILIKE）与 #414（GroupBy + Page）的模型形态。
type exprTestRow struct {
	ID     int64 `gorm:"primaryKey"`
	Status string
	Title  string
	Memo   string
}

func newMySQLDryRun(t *testing.T, log gormlogger.Interface) *gorm.DB {
	t.Helper()
	if log == nil {
		log = gormlogger.Default.LogMode(gormlogger.Silent)
	}
	db, err := gorm.Open(mysql.New(mysql.Config{
		DSN:                       "u:p@tcp(127.0.0.1:3306)/d",
		SkipInitializeWithVersion: true,
	}), &gorm.Config{
		DryRun:                 true,
		DisableAutomaticPing:   true,
		SkipDefaultTransaction: true,
		Logger:                 log,
	})
	if err != nil {
		t.Fatalf("open mysql dryrun dialector: %v", err)
	}
	return db
}

// sqlRecorder 收集 DryRun 渲染的 SQL 文本（不连真实库）。
type sqlRecorder struct {
	gormlogger.Interface
	mu   sync.Mutex
	sqls []string
}

func (r *sqlRecorder) LogMode(gormlogger.LogLevel) gormlogger.Interface { return r }

func (r *sqlRecorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	sql, _ := fc()
	r.mu.Lock()
	r.sqls = append(r.sqls, sql)
	r.mu.Unlock()
}

func (r *sqlRecorder) snapshot() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.sqls...)
}

// TestApplyQuery_MySQLGroupILIKE 回归（#413）：WhereGroup/OrGroup 组合片段里
// 的每个 ILIKE 都要改写为 LOWER(field) LIKE LOWER(?)，括号结构与其余条件、
// 占位符全部保留（旧实现只重写第一个匹配并丢弃其后整段，组合片段变成
// 不闭合的 LOWER((title) LIKE LOWER(?)，MySQL 1064，且占位符与绑定值不等）。
func TestApplyQuery_MySQLGroupILIKE(t *testing.T) {
	db := newMySQLDryRun(t, nil)

	render := func(q *crud.Query) (string, int) {
		stmt := ApplyQuery(db.Model(&exprTestRow{}), q).Find(&[]exprTestRow{}).Statement
		return stmt.SQL.String(), len(stmt.Vars)
	}
	assertNoILIKEAndBalanced := func(t *testing.T, sql string, vars int) {
		t.Helper()
		if strings.Contains(strings.ToUpper(sql), "ILIKE") {
			t.Errorf("MySQL 方言不应残留 ILIKE: %q", sql)
		}
		if strings.Count(sql, "?") != vars {
			t.Errorf("占位符数 %d != 绑定值数 %d: %q", strings.Count(sql, "?"), vars, sql)
		}
		if strings.Count(sql, "(") != strings.Count(sql, ")") {
			t.Errorf("括号不闭合: %q", sql)
		}
	}

	t.Run("WhereGroup 两个 ILIKE", func(t *testing.T) {
		q := crud.NewQuery().Where("status", "=", "ok").WhereGroup(func(g *crud.Query) *crud.Query {
			return g.Where("title", "ILIKE", "%y%").Or("memo", "ILIKE", "%z%")
		})
		sql, vars := render(q)
		assertNoILIKEAndBalanced(t, sql, vars)
		if vars != 3 {
			t.Errorf("绑定值数=%d, want 3: %q", vars, sql)
		}
		for _, want := range []string{"LOWER(title) LIKE LOWER(?)", "LOWER(memo) LIKE LOWER(?)", "status = ?"} {
			if !strings.Contains(sql, want) {
				t.Errorf("SQL 缺少 %q: %q", want, sql)
			}
		}
	})

	t.Run("WhereGroup 1 个 ILIKE + 1 个等值", func(t *testing.T) {
		q := crud.NewQuery().WhereGroup(func(g *crud.Query) *crud.Query {
			return g.Where("title", "ILIKE", "%y%").Or("memo", "=", "z")
		})
		sql, vars := render(q)
		assertNoILIKEAndBalanced(t, sql, vars)
		if vars != 2 {
			t.Errorf("绑定值数=%d, want 2: %q", vars, sql)
		}
		for _, want := range []string{"LOWER(title) LIKE LOWER(?)", "memo = ?"} {
			if !strings.Contains(sql, want) {
				t.Errorf("SQL 缺少 %q（组内其余条件不得被丢弃）: %q", want, sql)
			}
		}
	})

	t.Run("OrGroup ILIKE", func(t *testing.T) {
		q := crud.NewQuery().Where("status", "=", "ok").OrGroup(func(g *crud.Query) *crud.Query {
			return g.Where("title", "ILIKE", "%y%").Where("memo", "ILIKE", "%z%")
		})
		sql, vars := render(q)
		assertNoILIKEAndBalanced(t, sql, vars)
		if vars != 3 {
			t.Errorf("绑定值数=%d, want 3: %q", vars, sql)
		}
		for _, want := range []string{"LOWER(title) LIKE LOWER(?)", "LOWER(memo) LIKE LOWER(?)"} {
			if !strings.Contains(sql, want) {
				t.Errorf("SQL 缺少 %q: %q", want, sql)
			}
		}
	})
}

// TestApplyQuery_GroupByPage_SkipsPKTiebreak 回归（#414）：GroupBy + Page 时
// 不得注入 ORDER BY <主键>（主键不在分组列中，PG / MySQL ONLY_FULL_GROUP_BY
// 下直接报错）；未带 GROUP BY 的分页仍照旧注入主键 tiebreaker。
func TestApplyQuery_GroupByPage_SkipsPKTiebreak(t *testing.T) {
	db := newMySQLDryRun(t, nil)

	grouped := ApplyQuery(db.Model(&exprTestRow{}), crud.NewQuery().GroupBy("status").Page(1, 10)).
		Find(&[]exprTestRow{}).Statement.SQL.String()
	if !strings.Contains(strings.ToUpper(grouped), "GROUP BY") {
		t.Fatalf("测试前提失败：SQL 未带 GROUP BY: %q", grouped)
	}
	if strings.Contains(strings.ToUpper(grouped), "ORDER BY") {
		t.Errorf("GROUP BY + Page 不得注入 ORDER BY <主键>: %q", grouped)
	}

	control := ApplyQuery(db.Model(&exprTestRow{}), crud.NewQuery().Page(1, 10)).
		Find(&[]exprTestRow{}).Statement.SQL.String()
	if !strings.Contains(strings.ToUpper(control), "ORDER BY") {
		t.Errorf("无 GROUP BY 的分页仍应注入主键 tiebreaker: %q", control)
	}
}

// TestPaginateList_GroupBy_SkipsPKTiebreak 回归（#414）：PaginateList 走根包
// gormx.Paginate 的 applyPrimaryKeyTiebreak，同源问题必须同样跳过。
func TestPaginateList_GroupBy_SkipsPKTiebreak(t *testing.T) {
	rec := &sqlRecorder{Interface: gormlogger.Default.LogMode(gormlogger.Silent)}
	db := newMySQLDryRun(t, rec)
	if _, err := PaginateList[exprTestRow](db, pagination.NewPageRequest(1, 10), crud.NewQuery().GroupBy("status")); err != nil {
		t.Fatalf("PaginateList GroupBy: %v", err)
	}
	sqls := rec.snapshot()
	if len(sqls) == 0 {
		t.Fatal("未捕获到 PaginateList 渲染的 SQL")
	}
	foundGroup := false
	for _, sql := range sqls {
		up := strings.ToUpper(sql)
		if strings.Contains(up, "GROUP BY") {
			foundGroup = true
		}
		if strings.Contains(up, "GROUP BY") && strings.Contains(up, "ORDER BY") {
			t.Errorf("PaginateList GROUP BY 语句不得带 ORDER BY <主键>: %q", sql)
		}
	}
	if !foundGroup {
		t.Fatalf("测试前提失败：未捕获到含 GROUP BY 的 SQL: %v", sqls)
	}

}
