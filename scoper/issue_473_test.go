package scoper

import (
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #473 回归模型：父→子→孙三级关联，各表都带同名列 owner_id。
type n473Parent struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	Name    string
	Kids    []n473Child `gorm:"foreignKey:ParentID"`
}

func (n473Parent) TableName() string { return "n473_parents" }

type n473Child struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerID  int64 `gorm:"column:owner_id"`
	ParentID uint
	Title    string
	Parent   *n473Parent      `gorm:"foreignKey:ParentID"`
	Grands   []n473Grandchild `gorm:"foreignKey:KidID"`
}

func (n473Child) TableName() string { return "n473_children" }

type n473Grandchild struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	KidID   uint
	Title   string
	Mores   []n473Great `gorm:"foreignKey:GrandID"`
}

func (n473Grandchild) TableName() string { return "n473_grandchildren" }

type n473Great struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	GrandID uint
	Title   string
}

func (n473Great) TableName() string { return "n473_greats" }

func newScoper473DB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.New().String()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if merr := db.AutoMigrate(&n473Parent{}, &n473Child{}, &n473Grandchild{}, &n473Great{}); merr != nil {
		t.Fatal(merr)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

func n473KidTitles(kids []n473Child) []string {
	titles := make([]string, 0, len(kids))
	for _, k := range kids {
		titles = append(titles, k.Title)
	}
	return titles
}

// TestScope473_NestedPreloadBelongsToMiddleSegment：Preload("Parent.Kids")
// 的中间段 belongs-to Parent 查询必须带可见性谓词——UID=7 的子行 kCross 外键
// 指向 owner=8 的父行，旧实现只护住末段 Kids、中间段 Parent 无谓词整行读出。
func TestScope473_NestedPreloadBelongsToMiddleSegment(t *testing.T) {
	db := newScoper473DB(t)
	pOwn := n473Parent{OwnerID: 7, Name: "p-own"}
	pSecret := n473Parent{OwnerID: 8, Name: "p2-secret"}
	insertScoperRows(t, db, &pOwn, &pSecret)
	kMine := n473Child{OwnerID: 7, ParentID: pOwn.ID, Title: "k-mine"}
	kCross := n473Child{OwnerID: 7, ParentID: pSecret.ID, Title: "k-cross"}
	kOwnKid := n473Child{OwnerID: 7, ParentID: pOwn.ID, Title: "k-own-kid"}
	insertScoperRows(t, db, &kMine, &kCross, &kOwnKid)

	rule := NewRule[n473Child]("owner_id", func(c n473Child) int64 { return c.OwnerID })
	sub := Subject{UID: 7}

	// 对照：不挂 Scope 时越权父行确实可加载。
	var raw []n473Child
	if err := db.Preload("Parent.Kids").Where("n473_children.id = ?", kCross.ID).Find(&raw).Error; err != nil {
		t.Fatalf("对照 Preload 查询失败: %v", err)
	}
	if len(raw) != 1 || raw[0].Parent == nil || raw[0].Parent.Name != "p2-secret" {
		t.Fatalf("对照种子不符（越权面应真实存在）: %+v", raw)
	}

	// 嵌套点号 belongs-to：中间段 Parent 必须被谓词拦住。
	var kids []n473Child
	if err := db.Scopes(rule.Scope(sub)).Preload("Parent.Kids").
		Where("n473_children.id = ?", kCross.ID).Find(&kids).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(kids) != 1 {
		t.Fatalf("主查询应得 1 行, got %d", len(kids))
	}
	if kids[0].Parent != nil && kids[0].Parent.OwnerID != 7 {
		t.Fatalf("嵌套中间段 Parent 泄漏他租户整行: %+v", *kids[0].Parent)
	}

	// 正对照：同 owner 子行经嵌套拼写仍能加载本租户父行。
	var mineKids []n473Child
	if err := db.Scopes(rule.Scope(sub)).Preload("Parent.Kids").
		Where("n473_children.id = ?", kMine.ID).Find(&mineKids).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(mineKids) != 1 || mineKids[0].Parent == nil || mineKids[0].Parent.Name != "p-own" {
		t.Fatalf("同 owner 嵌套父行应正常加载, got %+v", mineKids)
	}
}

// TestScope473_NestedPreloadHasManyMiddleSegment：Preload("Kids.Grands") /
// Preload("Kids.Grands.Mores") 的中间段查询必须带可见性谓词——owner=8 的子行
// 挂在 UID=7 父行下时旧实现按全量读出（中间段无谓词）。
func TestScope473_NestedPreloadHasManyMiddleSegment(t *testing.T) {
	db := newScoper473DB(t)
	pMine := n473Parent{OwnerID: 7, Name: "p-mine"}
	insertScoperRows(t, db, &pMine)
	gMine := n473Grandchild{OwnerID: 7, Title: "g-mine"}
	gCross := n473Grandchild{OwnerID: 8, Title: "g-cross"}
	insertScoperRows(t, db, &gMine, &gCross)
	kMine := n473Child{OwnerID: 7, ParentID: pMine.ID, Title: "k-mine"}
	kCross := n473Child{OwnerID: 8, ParentID: pMine.ID, Title: "k-cross"}
	insertScoperRows(t, db, &kMine, &kCross)
	gMine.KidID = kMine.ID
	gCross.KidID = kMine.ID
	if err := db.Save(&gMine).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Save(&gCross).Error; err != nil {
		t.Fatal(err)
	}
	mMine := n473Great{OwnerID: 7, GrandID: gMine.ID, Title: "m-mine"}
	mCross := n473Great{OwnerID: 8, GrandID: gMine.ID, Title: "m-cross"}
	insertScoperRows(t, db, &mMine, &mCross)

	rule := NewRule[n473Parent]("owner_id", func(p n473Parent) int64 { return p.OwnerID })
	sub := Subject{UID: 7}

	// 对照：无 Scope 时中间段越权行确实能加载。
	var raw []n473Parent
	if err := db.Preload("Kids.Grands").Find(&raw).Error; err != nil {
		t.Fatalf("对照 Preload 查询失败: %v", err)
	}
	if len(raw) != 1 || len(raw[0].Kids) != 2 {
		t.Fatalf("对照种子不符: parents=%d kids=%d", len(raw), len(raw[0].Kids))
	}

	// 两段嵌套：Kids 中间段 + Grands 末段都受约束。
	var parents []n473Parent
	if err := db.Scopes(rule.Scope(sub)).Preload("Kids.Grands").Find(&parents).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(parents) != 1 {
		t.Fatalf("主查询应得 1 行, got %d", len(parents))
	}
	if got := n473KidTitles(parents[0].Kids); len(got) != 1 || got[0] != "k-mine" {
		t.Fatalf("Kids 中间段应只含本人子行, got %v", got)
	}
	if len(parents[0].Kids) == 1 && len(parents[0].Kids[0].Grands) != 1 {
		t.Fatalf("Grands 末段应只含本人孙行, got %v", parents[0].Kids[0].Grands)
	}

	// 三段嵌套：Kids 与 Grands 两层中间段都必须受约束。
	var depth3 []n473Parent
	if err := db.Scopes(rule.Scope(sub)).Preload("Kids.Grands.Mores").Find(&depth3).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(depth3) != 1 {
		t.Fatalf("主查询应得 1 行, got %d", len(depth3))
	}
	if got := n473KidTitles(depth3[0].Kids); len(got) != 1 || got[0] != "k-mine" {
		t.Fatalf("三层嵌套 Kids 中间段应只含本人子行, got %v", got)
	}
	if len(depth3[0].Kids) == 1 && len(depth3[0].Kids[0].Grands) == 1 {
		mores := depth3[0].Kids[0].Grands[0].Mores
		if len(mores) != 1 || mores[0].Title != "m-mine" {
			t.Fatalf("三层嵌套 Mores 末段应只含本人曾孙行, got %v", mores)
		}
	} else {
		t.Fatalf("三层嵌套 Grands 中间段应只含本人孙行, got %+v", depth3[0].Kids)
	}
}

// TestScope473_NestedPreloadCoexistsWithExplicitPrefix：用户显式
// Preload("Parent", cond) 与 Preload("Parent.Kids") 并存时，注入的中间段
// scope 必须与显式条件 AND 组合，不得覆盖用户条件。
func TestScope473_NestedPreloadCoexistsWithExplicitPrefix(t *testing.T) {
	db := newScoper473DB(t)
	pOwn := n473Parent{OwnerID: 7, Name: "p-own"}
	pSecret := n473Parent{OwnerID: 8, Name: "p2-secret"}
	insertScoperRows(t, db, &pOwn, &pSecret)
	kMine := n473Child{OwnerID: 7, ParentID: pOwn.ID, Title: "k-mine"}
	kCross := n473Child{OwnerID: 7, ParentID: pSecret.ID, Title: "k-cross"}
	insertScoperRows(t, db, &kMine, &kCross)

	rule := NewRule[n473Child]("owner_id", func(c n473Child) int64 { return c.OwnerID })
	sub := Subject{UID: 7}

	// 显式条件命中本人父行 → 正常加载。
	var mine []n473Child
	if err := db.Scopes(rule.Scope(sub)).
		Preload("Parent", "name = ?", "p-own").Preload("Parent.Kids").
		Where("n473_children.id = ?", kMine.ID).Find(&mine).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(mine) != 1 || mine[0].Parent == nil || mine[0].Parent.Name != "p-own" {
		t.Fatalf("显式前缀条件命中本人父行应加载, got %+v", mine)
	}

	// 显式条件指向他租户父行 → scope AND 显式条件后不得命中。
	var cross []n473Child
	if err := db.Scopes(rule.Scope(sub)).
		Preload("Parent", "name = ?", "p2-secret").Preload("Parent.Kids").
		Where("n473_children.id = ?", kMine.ID).Find(&cross).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(cross) != 1 {
		t.Fatalf("主查询应得 1 行, got %d", len(cross))
	}
	if cross[0].Parent != nil {
		t.Fatalf("显式条件与可见性谓词应 AND 组合, got %+v", *cross[0].Parent)
	}
}
