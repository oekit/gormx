package tenant

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"gorm.io/gorm"
)

func openRawScanDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := openDB(t)
	if err := Register(db); err != nil {
		t.Fatal(err)
	}
	bg := WithoutScope(context.Background())
	rows := []tenantRow{
		{ID: 1, TenantID: "acme", Note: "a1"},
		{ID: 2, TenantID: "acme", Note: "a2"},
		{ID: 3, TenantID: "globex", Note: "g1"},
	}
	for i := range rows {
		if err := db.WithContext(bg).Create(&rows[i]).Error; err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// TestRegisterRawScanAndRowAllowedWithTenant：合法租户 ctx 下手工拼了租户条件
// 的裸 SQL 走 Scan/Rows/Row（Row 回调链）必须与 Raw+Find 同口径可用——包文档
// 「Raw/Exec 裸 SQL 不经过回调、租户条件须手工拼」的文档化用法不可在 Scan/Row
// 路径上失效（旧实现恒 ErrNoTenant）。
func TestRegisterRawScanAndRowAllowedWithTenant(t *testing.T) {
	db := openRawScanDB(t)
	ctx := NewContext(context.Background(), "acme")

	t.Run("Raw+Scan 模型切片", func(t *testing.T) {
		var rows []tenantRow
		err := db.WithContext(ctx).Raw("SELECT * FROM tenant_rows WHERE tenant_id = ? ORDER BY id", "acme").Scan(&rows).Error
		if err != nil {
			t.Fatalf("Raw+Scan(切片) 应可用, got err=%v", err)
		}
		if len(rows) != 2 || rows[0].Note != "a1" || rows[1].Note != "a2" {
			t.Fatalf("Raw+Scan(切片) 行=%+v, want a1,a2", rows)
		}
	})

	t.Run("Raw+Scan map", func(t *testing.T) {
		var m map[string]any
		err := db.WithContext(ctx).Raw("SELECT note FROM tenant_rows WHERE id = ?", 1).Scan(&m).Error
		if err != nil {
			t.Fatalf("Raw+Scan(map) 应可用, got err=%v", err)
		}
		if m["note"] != "a1" {
			t.Fatalf("Raw+Scan(map) note=%v, want a1", m["note"])
		}
	})

	t.Run("Raw+Row", func(t *testing.T) {
		q := db.WithContext(ctx).Raw("SELECT note FROM tenant_rows WHERE id = ?", 1)
		row := q.Row()
		if row == nil {
			t.Fatal("Raw+Row 返回 nil *sql.Row")
		}
		var note string
		if err := row.Scan(&note); err != nil {
			t.Fatalf("Raw+Row.Scan 应可用, got err=%v (chain err=%v)", err, q.Error)
		}
		if note != "a1" {
			t.Fatalf("Raw+Row note=%q, want a1", note)
		}
		if q.Error != nil {
			t.Fatalf("Raw+Row 链上不应有错误, got %v", q.Error)
		}
	})

	t.Run("Raw+Rows", func(t *testing.T) {
		q := db.WithContext(ctx).Raw("SELECT note FROM tenant_rows WHERE tenant_id = ? ORDER BY id", "acme")
		rows, err := q.Rows()
		if err != nil {
			t.Fatalf("Raw+Rows 应可用, got err=%v", err)
		}
		defer func() { _ = rows.Close() }()
		var notes []string
		for rows.Next() {
			var note string
			if serr := rows.Scan(&note); serr != nil {
				t.Fatalf("Raw+Rows scan: %v", serr)
			}
			notes = append(notes, note)
		}
		if rerr := rows.Err(); rerr != nil {
			t.Fatalf("Raw+Rows err: %v", rerr)
		}
		if len(notes) != 2 || notes[0] != "a1" || notes[1] != "a2" {
			t.Fatalf("Raw+Rows notes=%v, want a1,a2", notes)
		}
	})

	t.Run("未声明租户的 Raw+Scan 仍 fail-closed", func(t *testing.T) {
		var rows []tenantRow
		err := db.WithContext(context.Background()).Raw("SELECT * FROM tenant_rows WHERE tenant_id = ?", "acme").Scan(&rows).Error
		if !errors.Is(err, ErrNoTenant) {
			t.Fatalf("无租户 ctx Raw+Scan 应 ErrNoTenant, got %v", err)
		}
	})

	t.Run("未声明租户的 Raw+Row 仍 fail-closed", func(t *testing.T) {
		q := db.WithContext(context.Background()).Raw("SELECT note FROM tenant_rows WHERE id = ?", 1)
		row := q.Row()
		if row == nil {
			t.Fatal("fail-closed 时 Row() 应返回非 nil *sql.Row")
		}
		var note string
		if err := row.Scan(&note); !errors.Is(err, sql.ErrNoRows) {
			t.Fatalf("无租户 Raw+Row.Scan 应 sql.ErrNoRows, got %v", err)
		}
		if !errors.Is(q.Error, ErrNoTenant) {
			t.Fatalf("无租户 Raw+Row 链上应 ErrNoTenant, got %v", q.Error)
		}
	})

	t.Run("WithoutScope 逃生门 Raw+Scan 照常", func(t *testing.T) {
		var rows []tenantRow
		err := db.WithContext(WithoutScope(context.Background())).Raw("SELECT * FROM tenant_rows ORDER BY id").Scan(&rows).Error
		if err != nil || len(rows) != 3 {
			t.Fatalf("WithoutScope Raw+Scan 应得 3 行, err=%v n=%d", err, len(rows))
		}
	})
}

// TestRegisterRawScanRowFindParity：同一段手工拼条件的裸 SQL 在 Find/Scan/Row
// 三种取结果形态下结果一致（Raw+Find 是既有可用路径）。
func TestRegisterRawScanRowFindParity(t *testing.T) {
	db := openRawScanDB(t)
	ctx := NewContext(context.Background(), "acme")
	const q = "SELECT * FROM tenant_rows WHERE tenant_id = ? ORDER BY id"

	var viaFind []tenantRow
	if err := db.WithContext(ctx).Raw(q, "acme").Find(&viaFind).Error; err != nil {
		t.Fatalf("Raw+Find: %v", err)
	}
	var viaScan []tenantRow
	if err := db.WithContext(ctx).Raw(q, "acme").Scan(&viaScan).Error; err != nil {
		t.Fatalf("Raw+Scan: %v", err)
	}
	if len(viaFind) != 2 || len(viaScan) != 2 {
		t.Fatalf("Find/Scan 行数应一致为 2: find=%d scan=%d", len(viaFind), len(viaScan))
	}
	for i := range viaFind {
		if viaFind[i].ID != viaScan[i].ID {
			t.Fatalf("Find/Scan 第 %d 行不一致: find=%+v scan=%+v", i, viaFind[i], viaScan[i])
		}
	}
}

// TestRegisterNonRawSchemaNilStillFailClosed：Schema 缺失且非 Raw 形态（无 SQL
// 文本的 Table(...) 语句）维持 fail-closed ErrNoTenant——放行面仅限 Raw 形态。
func TestRegisterNonRawSchemaNilStillFailClosed(t *testing.T) {
	db := openRawScanDB(t)
	ctx := NewContext(context.Background(), "acme")

	q := db.WithContext(ctx).Table("tenant_rows").Where("tenant_id = ?", "acme")
	row := q.Row()
	if row == nil {
		t.Fatal("fail-closed 时 Row() 应返回非 nil *sql.Row")
	}
	var note string
	if serr := row.Scan(&note); !errors.Is(serr, sql.ErrNoRows) {
		t.Fatalf("非 Raw Schema 缺失 Row().Scan 应 sql.ErrNoRows, got %v", serr)
	}
	if !errors.Is(q.Error, ErrNoTenant) {
		t.Fatalf("非 Raw Schema 缺失 Row() 链上应 ErrNoTenant, got %v", q.Error)
	}

	var dest []tenantRow
	if serr := db.WithContext(ctx).Table("tenant_rows").Where("tenant_id = ?", "acme").Scan(&dest).Error; !errors.Is(serr, ErrNoTenant) {
		t.Fatalf("非 Raw Schema 缺失 Table+Scan 应 ErrNoTenant, got %v", serr)
	}
}
