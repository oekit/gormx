package scoper

import (
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #463 回归模型：B1 形态——父子表都带同名列 owner_id。
type sParent struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	Name    string
}

func (sParent) TableName() string { return "s_parents" }

type sChild struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerID  int64 `gorm:"column:owner_id"`
	ParentID uint
	Title    string
	Parent   *sParent `gorm:"foreignKey:ParentID"`
}

func (sChild) TableName() string { return "s_children" }

// B2 形态：关联表的所有者列叫别的名字（owner_uid）。
type sAsset struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerUID int64 `gorm:"column:owner_uid"`
	Secret   string
}

func (sAsset) TableName() string { return "s_assets" }

type sLink struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	AssetID uint
	Asset   *sAsset `gorm:"foreignKey:AssetID"`
}

func (sLink) TableName() string { return "s_links" }

// builtin 形态：父子表都带 owner_id 与 is_builtin。
type sbParent struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	Builtin bool  `gorm:"column:is_builtin"`
	Name    string
}

func (sbParent) TableName() string { return "sb_parents" }

type sbChild struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerID  int64 `gorm:"column:owner_id"`
	Builtin  bool  `gorm:"column:is_builtin"`
	ParentID uint
	Parent   *sbParent `gorm:"foreignKey:ParentID"`
}

func (sbChild) TableName() string { return "sb_children" }

func newScoperIssueDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.New().String()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if merr := db.AutoMigrate(&sParent{}, &sChild{}, &sAsset{}, &sLink{}, &sbParent{}, &sbChild{}); merr != nil {
		t.Fatal(merr)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

func insertScoperRows(t *testing.T, db *gorm.DB, rows ...any) {
	t.Helper()
	for _, row := range rows {
		if err := db.Create(row).Error; err != nil {
			t.Fatalf("seed %T: %v", row, err)
		}
	}
}

// TestScope_JoinsSameOwnerColumn B1：主查询 Joins 同带 owner_id 的关联表时
// 谓词列必须带主表限定（不再 ambiguous column name: owner_id），且可见集合
// 与不带 Joins 时一致；关联表同谓词带别名限定（他 owner 的父行为 nil）。
func TestScope_JoinsSameOwnerColumn(t *testing.T) {
	db := newScoperIssueDB(t)
	p7 := sParent{OwnerID: 7, Name: "mine-parent"}
	p8 := sParent{OwnerID: 8, Name: "other-parent"}
	insertScoperRows(t, db, &p7, &p8)

	mine := sChild{OwnerID: 7, ParentID: p7.ID, Title: "mine-1"}
	cross := sChild{OwnerID: 7, ParentID: p8.ID, Title: "mine-cross-parent"}
	other := sChild{OwnerID: 8, ParentID: p8.ID, Title: "others"}
	insertScoperRows(t, db, &mine, &cross, &other)

	rule := NewRule[sChild]("owner_id", func(c sChild) int64 { return c.OwnerID })
	sub := Subject{UID: 7}

	var plain []sChild
	if err := db.Scopes(rule.Scope(sub)).Order("s_children.id").Find(&plain).Error; err != nil {
		t.Fatalf("无 JOIN 对照查询失败: %v", err)
	}
	plainIDs := make([]uint, 0, len(plain))
	for _, row := range plain {
		plainIDs = append(plainIDs, row.ID)
	}

	var rows []sChild
	if err := db.Scopes(rule.Scope(sub)).Joins("Parent").Order("s_children.id").Find(&rows).Error; err != nil {
		t.Fatalf("Joins(\"Parent\") 查询失败（谓词未带表限定？）: %v", err)
	}
	gotIDs := make([]uint, 0, len(rows))
	for _, row := range rows {
		gotIDs = append(gotIDs, row.ID)
		if row.OwnerID != 7 {
			t.Errorf("不可见行泄漏: %+v", row)
		}
		switch row.ID {
		case mine.ID:
			if row.Parent == nil || row.Parent.OwnerID != 7 || row.Parent.Name != "mine-parent" {
				t.Errorf("同 owner 父行应加载，实得 %+v", row.Parent)
			}
		case cross.ID:
			if row.Parent != nil {
				t.Errorf("他 owner 父行应被关联谓词拦下为 nil，实得 %+v", row.Parent)
			}
		}
	}
	if len(gotIDs) != len(plainIDs) {
		t.Fatalf("带 Joins 的可见集合应与不带 Joins 一致: plain=%v joins=%v", plainIDs, gotIDs)
	}
	for i := range plainIDs {
		if gotIDs[i] != plainIDs[i] {
			t.Errorf("可见集合漂移: plain=%v joins=%v", plainIDs, gotIDs)
		}
	}
}

// TestScope_JoinsUnrelatedOwnerColumn B2：关联表不带同名 owner 列（owner_uid）
// 时关联行不受可见性约束——旧实现把 owner_uid=99 的资产原样读出；新实现
// fail-closed：LEFT JOIN 关联为 nil，INNER JOIN 整行被过滤。
func TestScope_JoinsUnrelatedOwnerColumn(t *testing.T) {
	db := newScoperIssueDB(t)
	asset := sAsset{OwnerUID: 99, Secret: "owner-99-asset-secret"}
	insertScoperRows(t, db, &asset)
	link := sLink{OwnerID: 7, AssetID: asset.ID}
	otherLink := sLink{OwnerID: 8, AssetID: asset.ID}
	insertScoperRows(t, db, &link, &otherLink)

	rule := NewRule[sLink]("owner_id", func(l sLink) int64 { return l.OwnerID })
	sub := Subject{UID: 7}

	// 对照：不挂 Scope 时关联确实能加载（证明种子数据与关联关系成立）。
	var raw []sLink
	if err := db.Joins("Asset").Order("s_links.id").Find(&raw).Error; err != nil {
		t.Fatalf("无 Scope 对照查询失败: %v", err)
	}
	if len(raw) != 2 || raw[0].Asset == nil || raw[0].Asset.Secret != "owner-99-asset-secret" {
		t.Fatalf("对照种子不符合预期: %+v", raw)
	}

	var links []sLink
	if err := db.Scopes(rule.Scope(sub)).Joins("Asset").Order("s_links.id").Find(&links).Error; err != nil {
		t.Fatalf("Scopes+Joins 查询失败: %v", err)
	}
	if len(links) != 1 || links[0].ID != link.ID {
		t.Fatalf("主表可见集合应仅 uid=7 的 link，实得 %+v", links)
	}
	if links[0].Asset != nil {
		t.Errorf("无同名 owner 列的关联行应按 fail-closed 不可见（nil），实得 %+v", links[0].Asset)
	}

	var inner []sLink
	if err := db.Scopes(rule.Scope(sub)).InnerJoins("Asset").Find(&inner).Error; err != nil {
		t.Fatalf("Scopes+InnerJoins 查询失败: %v", err)
	}
	if len(inner) != 0 {
		t.Errorf("InnerJoins 下不可见关联应整行过滤，实得 %+v", inner)
	}
}

// TestScope_JoinsBuiltinRows 内置行可见规则同套到关联表：关联表带同名 owner
// 列与内置列时谓词为 (别名.owner = uid OR 别名.builtin = true)。
func TestScope_JoinsBuiltinRows(t *testing.T) {
	db := newScoperIssueDB(t)
	p7 := sbParent{OwnerID: 7, Name: "mine-parent"}
	pOther := sbParent{OwnerID: 8, Name: "others-parent"}
	pBuiltin := sbParent{OwnerID: 0, Builtin: true, Name: "builtin-parent"}
	insertScoperRows(t, db, &p7, &pOther, &pBuiltin)

	cMine := sbChild{OwnerID: 7, ParentID: p7.ID}
	cOther := sbChild{OwnerID: 7, ParentID: pOther.ID}
	cBuiltin := sbChild{OwnerID: 7, ParentID: pBuiltin.ID}
	cHidden := sbChild{OwnerID: 8, ParentID: pOther.ID}
	insertScoperRows(t, db, &cMine, &cOther, &cBuiltin, &cHidden)

	rule := NewRule[sbChild]("owner_id", func(c sbChild) int64 { return c.OwnerID },
		WithBuiltinRows("is_builtin", true, func(c sbChild) bool { return c.Builtin }))
	sub := Subject{UID: 7}

	var rows []sbChild
	if err := db.Scopes(rule.Scope(sub)).Joins("Parent").Order("sb_children.id").Find(&rows).Error; err != nil {
		t.Fatalf("Scopes+Joins 查询失败: %v", err)
	}
	if len(rows) != 3 {
		t.Fatalf("主表应可见 uid=7 的 3 行，实得 %d: %+v", len(rows), rows)
	}
	for _, row := range rows {
		switch row.ID {
		case cMine.ID:
			if row.Parent == nil || row.Parent.Name != "mine-parent" {
				t.Errorf("本人父行应加载，实得 %+v", row.Parent)
			}
		case cOther.ID:
			if row.Parent != nil {
				t.Errorf("他 owner 非内置父行应为 nil，实得 %+v", row.Parent)
			}
		case cBuiltin.ID:
			if row.Parent == nil || row.Parent.Name != "builtin-parent" {
				t.Errorf("内置父行应对所有人可见，实得 %+v", row.Parent)
			}
		}
	}
}

// TestScope_SQLQualifiedShape 形态锚定：主表谓词带主表限定、关联 JOIN ON
// 带关联表别名限定的同款谓词。
func TestScope_SQLQualifiedShape(t *testing.T) {
	db := newScoperIssueDB(t)
	rule := NewRule[sChild]("owner_id", func(c sChild) int64 { return c.OwnerID })
	dry := db.Session(&gorm.Session{DryRun: true})
	tx := dry.Model(&sChild{}).Scopes(rule.Scope(Subject{UID: 7})).Joins("Parent").Find(&[]sChild{})
	sql := tx.Statement.SQL.String()
	if !strings.Contains(sql, "`s_children`.`owner_id` = ?") {
		t.Errorf("主表谓词应带表限定, got: %s", sql)
	}
	if !strings.Contains(sql, "`Parent`.`owner_id` = ?") {
		t.Errorf("关联 JOIN ON 应带关联表别名限定的谓词, got: %s", sql)
	}
}
