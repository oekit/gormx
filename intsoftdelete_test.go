package gormx

import (
	"strings"
	"testing"

	"gorm.io/gorm"
	"gorm.io/gorm/schema"
)

// intSDRow 是 IntSoftDelete 的测试模型（deleted TINYINT：0=未删 1=已删）。
type intSDRow struct {
	ID      int           `gorm:"primaryKey"`
	Name    string        `gorm:"column:name"`
	Deleted IntSoftDelete `gorm:"column:deleted;softDelete;default:0"`
}

func (intSDRow) TableName() string { return "t_int_soft_delete" }

func TestIntSoftDeleteValue(t *testing.T) {
	v, err := IntSoftDeleteAlive.Value()
	if err != nil {
		t.Fatalf("Value() error = %v", err)
	}
	if v != 0 {
		t.Fatalf("IntSoftDeleteAlive.Value() = %v, want 0", v)
	}
	v, err = IntSoftDeleteRemoved.Value()
	if err != nil {
		t.Fatalf("Value() error = %v", err)
	}
	if v != 1 {
		t.Fatalf("IntSoftDeleteRemoved.Value() = %v, want 1", v)
	}
}

// Scan 的关键语义：非数字字节串退回「未删」（0）——与既有消费方一致。
func TestIntSoftDeleteScan(t *testing.T) {
	cases := []struct {
		in   any
		want IntSoftDelete
	}{
		{nil, IntSoftDeleteAlive},
		{int64(1), IntSoftDeleteRemoved},
		{int(0), IntSoftDeleteAlive},
		{[]byte("1"), IntSoftDeleteRemoved},
		{[]byte("0"), IntSoftDeleteAlive},
	}
	for _, c := range cases {
		var d IntSoftDelete
		if err := d.Scan(c.in); err != nil {
			t.Fatalf("Scan(%v) error = %v", c.in, err)
		}
		if d != c.want {
			t.Fatalf("Scan(%v) = %v, want %v", c.in, d, c.want)
		}
	}
}

// #231：非法 []byte / 未知驱动类型 fail-closed——此前静默置 Alive，
// 「已删行被读成未删」是数据暴露方向的假阴性。
func TestIntSoftDeleteScanFailClosed(t *testing.T) {
	var d IntSoftDelete
	if err := d.Scan([]byte("xx")); err == nil {
		t.Fatal("非法字节应报错(fail-closed),此前静默置 Alive")
	}
	if err := d.Scan(3.14); err == nil {
		t.Fatal("未知驱动类型应报错(fail-closed)")
	}
}

// 关键语义：零值实体不会被误判为已删；Unscoped 能看到已删行。
func TestIntSoftDeleteZeroValueIsAlive(t *testing.T) {
	db := newTestDB(t, &intSDRow{})
	db.Create(&intSDRow{ID: 1, Name: "a"})
	db.Create(&intSDRow{ID: 2, Name: "b", Deleted: IntSoftDeleteRemoved})

	var got []intSDRow
	if err := db.Find(&got).Error; err != nil {
		t.Fatalf("Find() error = %v", err)
	}
	if len(got) != 1 || got[0].ID != 1 {
		t.Fatalf("scoped Find() got %+v, want only id=1", got)
	}

	var all []intSDRow
	if err := db.Unscoped().Find(&all).Error; err != nil {
		t.Fatalf("Unscoped Find() error = %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("Unscoped Find() got %d rows, want 2", len(all))
	}
}

// 关键语义：Delete 改写成 UPDATE deleted=1，不物理删行。
func TestIntSoftDeleteDeleteBecomesUpdate(t *testing.T) {
	db := newTestDB(t, &intSDRow{})
	db.Create(&intSDRow{ID: 1, Name: "a"})

	if err := db.Delete(&intSDRow{ID: 1}).Error; err != nil {
		t.Fatalf("Delete() error = %v", err)
	}

	var n int64
	db.Unscoped().Model(&intSDRow{}).Where("id = ?", 1).Count(&n)
	if n != 1 {
		t.Fatalf("row physically deleted: count = %d, want 1", n)
	}
	var deleted IntSoftDelete
	db.Unscoped().Model(&intSDRow{}).Where("id = ?", 1).Select("deleted").Scan(&deleted)
	if deleted != IntSoftDeleteRemoved {
		t.Fatalf("deleted = %v, want %v", deleted, IntSoftDeleteRemoved)
	}
}

// 三个子句接口必须实现（GORM 靠类型断言接线，编译期查不出漏实现）。
func TestIntSoftDeleteClausesImplemented(t *testing.T) {
	var d IntSoftDelete
	f := &schema.Field{}
	if got := d.QueryClauses(f); len(got) == 0 {
		t.Fatal("QueryClauses returned empty")
	}
	if got := d.UpdateClauses(f); len(got) == 0 {
		t.Fatal("UpdateClauses returned empty")
	}
	if got := d.DeleteClauses(f); len(got) == 0 {
		t.Fatal("DeleteClauses returned empty")
	}
	var _ = gorm.Statement{} // 确认 gorm 包路径与仓内一致
}

// TestUniqueAliveIndexSQL 覆盖部分唯一索引 DDL 生成辅助的方言分派、默认值与
// fail-closed 标识符白名单校验（#346）。
func TestUniqueAliveIndexSQL(t *testing.T) {
	t.Run("PostgreSQL 单列与默认 deletedCol", func(t *testing.T) {
		got, err := UniqueAliveIndexSQL("postgres", "idx_users_email_alive", "users", "", "email")
		if err != nil {
			t.Fatalf("UniqueAliveIndexSQL: %v", err)
		}
		want := `CREATE UNIQUE INDEX IF NOT EXISTS "idx_users_email_alive" ON "users" ("email") WHERE "deleted" = 0`
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})

	t.Run("PostgreSQL 多列 + schema 限定表名 + 自定义 deletedCol", func(t *testing.T) {
		got, err := UniqueAliveIndexSQL("POSTGRES", "ux_tenant_code", "public.accounts", "is_deleted", "tenant_id", "code")
		if err != nil {
			t.Fatalf("UniqueAliveIndexSQL: %v", err)
		}
		want := `CREATE UNIQUE INDEX IF NOT EXISTS "ux_tenant_code" ON "public"."accounts" ("tenant_id", "code") WHERE "is_deleted" = 0`
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})

	t.Run("SQLite 单列与多列", func(t *testing.T) {
		got, err := UniqueAliveIndexSQL(" sqlite ", "ux_items_code", "items", "deleted", "org_id", "code")
		if err != nil {
			t.Fatalf("UniqueAliveIndexSQL: %v", err)
		}
		want := `CREATE UNIQUE INDEX IF NOT EXISTS "ux_items_code" ON "items" ("org_id", "code") WHERE "deleted" = 0`
		if got != want {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})

	t.Run("MySQL 显式报错并提示生成列替代方案", func(t *testing.T) {
		_, err := UniqueAliveIndexSQL("mysql", "idx_users_email", "users", "deleted", "email")
		if err == nil {
			t.Fatal("mysql 不支持 WHERE 部分唯一索引，必须报错")
		}
		if !strings.Contains(err.Error(), "mysql") || !strings.Contains(err.Error(), "生成列") {
			t.Errorf("错误信息应说明 mysql 不支持并指引生成列替代，got %v", err)
		}
	})

	t.Run("未知或空方言报错", func(t *testing.T) {
		for _, d := range []string{"", "mssql", "oracle"} {
			if _, err := UniqueAliveIndexSQL(d, "idx_a", "t", "deleted", "c"); err == nil {
				t.Errorf("dialect %q 应报错", d)
			}
		}
	})

	t.Run("非法参数与注入载荷 fail-closed", func(t *testing.T) {
		cases := []struct {
			name       string
			indexName  string
			tableName  string
			deletedCol string
			cols       []string
		}{
			{"空索引名", "", "users", "deleted", []string{"email"}},
			{"数字开头索引名", "1idx", "users", "deleted", []string{"email"}},
			{"索引名含点", "a.b", "users", "deleted", []string{"email"}},
			{"索引名注入", `idx"; DROP TABLE users; --`, "users", "deleted", []string{"email"}},
			{"空表名", "idx_a", "", "deleted", []string{"email"}},
			{"三段表名", "idx_a", "a.b.c", "deleted", []string{"email"}},
			{"末尾点表名", "idx_a", "public.", "deleted", []string{"email"}},
			{"开头点表名", "idx_a", ".users", "deleted", []string{"email"}},
			{"表名注入", "users; DROP TABLE x", "users; DROP TABLE x", "deleted", []string{"email"}},
			{"软删列注入", "idx_a", "users", "deleted = 0 OR 1=1", []string{"email"}},
			{"软删列含点", "idx_a", "users", "t.deleted", []string{"email"}},
			{"空列列表", "idx_a", "users", "deleted", nil},
			{"列名含逗号注入", "idx_a", "users", "deleted", []string{"email, id"}},
			{"列名含引号", "idx_a", "users", "deleted", []string{`"email"`}},
			{"重复列（大小写不敏感）", "idx_a", "users", "deleted", []string{"Email", "email"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				if _, err := UniqueAliveIndexSQL("postgres", tc.indexName, tc.tableName, tc.deletedCol, tc.cols...); err == nil {
					t.Errorf("%s: expected error, got nil", tc.name)
				}
			})
		}
	})
}

type intSDUniqueRow struct {
	ID      int           `gorm:"primaryKey;autoIncrement"`
	Code    string        `gorm:"column:code"`
	Deleted IntSoftDelete `gorm:"column:deleted;softDelete;default:0"`
}

func (intSDUniqueRow) TableName() string { return "t_int_sd_unique" }

// TestIntSoftDelete_UniqueAliveIndex_SQLiteE2E 端到端钉子测试（#346）：
// 使用 UniqueAliveIndexSQL 在真实 SQLite 建部分唯一索引后：
//   - 同唯一键活跃行重复插入仍触发 IsUniqueViolation；
//   - 软删后使用相同业务唯一键重建必须成功；
//   - 重建后再插入同键活跃行仍触发 IsUniqueViolation。
func TestIntSoftDelete_UniqueAliveIndex_SQLiteE2E(t *testing.T) {
	db := newTestDB(t, &intSDUniqueRow{})

	ddl, err := UniqueAliveIndexSQL("sqlite", "ux_int_sd_unique_code_alive", "t_int_sd_unique", "deleted", "code")
	if err != nil {
		t.Fatalf("UniqueAliveIndexSQL: %v", err)
	}
	if err := db.Exec(ddl).Error; err != nil {
		t.Fatalf("exec partial unique index DDL (%s): %v", ddl, err)
	}

	first := &intSDUniqueRow{Code: "alpha"}
	if err := db.Create(first).Error; err != nil {
		t.Fatalf("first Create: %v", err)
	}

	// 活跃行重复必须被唯一索引挡住
	if err := db.Create(&intSDUniqueRow{Code: "alpha"}).Error; !IsUniqueViolation(err) {
		t.Fatalf("duplicate alive Create err = %v, want IsUniqueViolation=true", err)
	}

	// 软删（deleted = 1）
	if err := db.Delete(first).Error; err != nil {
		t.Fatalf("soft Delete: %v", err)
	}

	// 删后重建同唯一键必须成功（部分唯一索引仅约束 deleted = 0）
	recreated := &intSDUniqueRow{Code: "alpha"}
	if err := db.Create(recreated).Error; err != nil {
		t.Fatalf("recreate after soft delete must succeed, got %v", err)
	}

	// 重建后的活跃行再次重复仍被唯一索引挡住
	if err := db.Create(&intSDUniqueRow{Code: "alpha"}).Error; !IsUniqueViolation(err) {
		t.Fatalf("duplicate after recreate err = %v, want IsUniqueViolation=true", err)
	}

	var aliveCount, totalCount int64
	if err := db.Model(&intSDUniqueRow{}).Count(&aliveCount).Error; err != nil {
		t.Fatalf("alive count: %v", err)
	}
	if err := db.Unscoped().Model(&intSDUniqueRow{}).Count(&totalCount).Error; err != nil {
		t.Fatalf("total count: %v", err)
	}
	if aliveCount != 1 || totalCount != 2 {
		t.Errorf("alive/total = %d/%d, want 1/2", aliveCount, totalCount)
	}
}
