package scoper

import (
	"strings"
	"testing"

	"github.com/glebarez/sqlite"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// #466 回归模型：父→子 has-many 与子→父 belongs-to 两个方向共用同一对表。
type p466Parent struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	Name    string
	Kids    []p466Child `gorm:"foreignKey:ParentID"`
}

func (p466Parent) TableName() string { return "p466_parents" }

type p466Child struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerID  int64 `gorm:"column:owner_id"`
	ParentID uint
	Title    string
	Parent   *p466Parent `gorm:"foreignKey:ParentID"`
}

func (p466Child) TableName() string { return "p466_children" }

// builtin 形态：父子都带 owner_id 与 is_builtin。
type p466BParent struct {
	ID      uint  `gorm:"primaryKey"`
	OwnerID int64 `gorm:"column:owner_id"`
	Builtin bool  `gorm:"column:is_builtin"`
	Name    string
	Kids    []p466BChild `gorm:"foreignKey:ParentID"`
}

func (p466BParent) TableName() string { return "p466b_parents" }

type p466BChild struct {
	ID       uint  `gorm:"primaryKey"`
	OwnerID  int64 `gorm:"column:owner_id"`
	Builtin  bool  `gorm:"column:is_builtin"`
	ParentID uint
	Title    string
	Parent   *p466BParent `gorm:"foreignKey:ParentID"`
}

func (p466BChild) TableName() string { return "p466b_children" }

func newScoperPreloadDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open("file:"+uuid.New().String()+"?mode=memory&cache=shared"), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
	if err != nil {
		t.Fatal(err)
	}
	if merr := db.AutoMigrate(&p466Parent{}, &p466Child{}, &p466BParent{}, &p466BChild{}, &sAsset{}, &sLink{}); merr != nil {
		t.Fatal(merr)
	}
	t.Cleanup(func() {
		sqlDB, _ := db.DB()
		_ = sqlDB.Close()
	})
	return db
}

func p466KidTitles(kids []p466Child) []string {
	titles := make([]string, 0, len(kids))
	for _, k := range kids {
		titles = append(titles, k.Title)
	}
	return titles
}

// TestScope_PreloadHasManyVisibility：db.Scopes(rule.Scope(sub)).Preload("Kids")
// 的 has-many 关联查询必须带可见性谓词——owner=2 的子行（外键指向 UID=1 的父行）
// 不得被 Preload 整行读出；同 owner 子行照常加载。旧实现关联查询无谓词，泄漏。
func TestScope_PreloadHasManyVisibility(t *testing.T) {
	db := newScoperPreloadDB(t)
	mine := p466Parent{OwnerID: 7, Name: "mine-parent"}
	other := p466Parent{OwnerID: 8, Name: "other-parent"}
	insertScoperRows(t, db, &mine, &other)
	mineKid := p466Child{OwnerID: 7, ParentID: mine.ID, Title: "mine-kid"}
	crossKid := p466Child{OwnerID: 8, ParentID: mine.ID, Title: "other-kid-cross-fk"}
	insertScoperRows(t, db, &mineKid, &crossKid)

	rule := NewRule[p466Parent]("owner_id", func(p p466Parent) int64 { return p.OwnerID })
	sub := Subject{UID: 7}

	// 对照：不挂 Scope 时关联确实能加载（种子与关联关系成立，泄漏面真实存在）。
	var raw []p466Parent
	if err := db.Preload("Kids").Order("p466_parents.id").Find(&raw).Error; err != nil {
		t.Fatalf("对照 Preload 查询失败: %v", err)
	}
	if len(raw) != 2 || len(raw[0].Kids) != 2 {
		t.Fatalf("对照种子不符: parents=%d mineKids=%d", len(raw), len(raw[0].Kids))
	}

	cases := []struct {
		name     string
		scopeSub Subject
		wantKids []string
	}{
		{name: "非 admin 只加载本人子行", scopeSub: sub, wantKids: []string{"mine-kid"}},
		{name: "admin 全量可见", scopeSub: Subject{UID: 7, Admin: true}, wantKids: []string{"mine-kid", "other-kid-cross-fk"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var parents []p466Parent
			if err := db.Scopes(rule.Scope(tc.scopeSub)).Preload("Kids").Order("p466_parents.id").Find(&parents).Error; err != nil {
				t.Fatalf("Preload 查询失败: %v", err)
			}
			byName := map[string]p466Parent{}
			for _, p := range parents {
				byName[p.Name] = p
				if !tc.scopeSub.Admin && p.OwnerID != 7 {
					t.Errorf("主体不可见父行泄漏: %+v", p)
				}
			}
			got := byName["mine-parent"]
			gotTitles := p466KidTitles(got.Kids)
			if len(gotTitles) != len(tc.wantKids) {
				t.Fatalf("Preload(Kids) 可见子行=%v, want %v", gotTitles, tc.wantKids)
			}
			for i := range tc.wantKids {
				if gotTitles[i] != tc.wantKids[i] {
					t.Errorf("Preload(Kids) 可见子行=%v, want %v", gotTitles, tc.wantKids)
					break
				}
			}
		})
	}
}

// TestScope_PreloadBelongsToVisibility：belongs-to 方向——UID=1 的子行经越权外键
// Preload("Parent") 不得读出他租户父行（Parent 为 nil）；同 owner 父行照常加载。
func TestScope_PreloadBelongsToVisibility(t *testing.T) {
	db := newScoperPreloadDB(t)
	pa := p466Parent{OwnerID: 7, Name: "p-mine"}
	pb := p466Parent{OwnerID: 8, Name: "p-other-secret"}
	insertScoperRows(t, db, &pa, &pb)
	legit := p466Child{OwnerID: 7, ParentID: pa.ID, Title: "legit"}
	evil := p466Child{OwnerID: 7, ParentID: pb.ID, Title: "evil-cross-fk"}
	insertScoperRows(t, db, &legit, &evil)

	rule := NewRule[p466Child]("owner_id", func(c p466Child) int64 { return c.OwnerID })
	sub := Subject{UID: 7}

	// 对照：不挂 Scope 时 evil 确实读到他租户父行（泄漏面真实存在）。
	var raw []p466Child
	if err := db.Preload("Parent").Order("p466_children.id").Find(&raw).Error; err != nil {
		t.Fatalf("对照 Preload 查询失败: %v", err)
	}
	if raw[1].Parent == nil || raw[1].Parent.OwnerID != 8 {
		t.Fatalf("对照种子不符: evil.Parent=%+v", raw[1].Parent)
	}

	cases := []struct {
		name        string
		scopeSub    Subject
		wantEvilNil bool
	}{
		{name: "非 admin 越权外键父行为 nil", scopeSub: sub, wantEvilNil: true},
		{name: "admin 全量可见", scopeSub: Subject{UID: 7, Admin: true}, wantEvilNil: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var kids []p466Child
			if err := db.Scopes(rule.Scope(tc.scopeSub)).Preload("Parent").Order("p466_children.id").Find(&kids).Error; err != nil {
				t.Fatalf("Preload 查询失败: %v", err)
			}
			if len(kids) != 2 {
				t.Fatalf("主查询应得 2 行, got %d", len(kids))
			}
			byTitle := map[string]p466Child{}
			for _, k := range kids {
				byTitle[k.Title] = k
			}
			if got := byTitle["legit"].Parent; got == nil || got.OwnerID != 7 || got.Name != "p-mine" {
				t.Errorf("同 owner 父行应照常加载, got %+v", got)
			}
			got := byTitle["evil-cross-fk"].Parent
			if tc.wantEvilNil {
				if got != nil {
					t.Errorf("Preload(Parent) 经越权外键读出他租户父行: %+v (want nil)", *got)
				}
				return
			}
			if got == nil || got.OwnerID != 8 {
				t.Errorf("admin 应加载全部父行, got %+v", got)
			}
		})
	}
}

// TestScope_PreloadBuiltinRows：Preload 关联查询沿用 owner/builtin 列语义——
// 目标表带 builtin 列时 (owner = uid OR is_builtin = true)，不带时仅 owner。
func TestScope_PreloadBuiltinRows(t *testing.T) {
	db := newScoperPreloadDB(t)
	owner := func(p p466BParent) int64 { return p.OwnerID }
	ruleParent := NewRule[p466BParent]("owner_id", owner,
		WithBuiltinRows("is_builtin", true, func(p p466BParent) bool { return p.Builtin }))
	ruleChild := NewRule[p466BChild]("owner_id", func(c p466BChild) int64 { return c.OwnerID },
		WithBuiltinRows("is_builtin", true, func(c p466BChild) bool { return c.Builtin }))
	sub := Subject{UID: 7}

	mine := p466BParent{OwnerID: 7, Name: "mine-b"}
	insertScoperRows(t, db, &mine)
	own := p466BChild{OwnerID: 7, ParentID: mine.ID, Title: "own"}
	shared := p466BChild{OwnerID: 8, Builtin: true, ParentID: mine.ID, Title: "builtin-other"}
	secret := p466BChild{OwnerID: 8, Builtin: false, ParentID: mine.ID, Title: "secret-other"}
	insertScoperRows(t, db, &own, &shared, &secret)

	t.Run("has-many Preload 纳入内置行", func(t *testing.T) {
		var parents []p466BParent
		if err := db.Scopes(ruleParent.Scope(sub)).Preload("Kids").Order("p466b_parents.id").Find(&parents).Error; err != nil {
			t.Fatalf("Preload 查询失败: %v", err)
		}
		if len(parents) != 1 {
			t.Fatalf("主查询应得 1 行, got %d", len(parents))
		}
		got := make([]string, 0, len(parents[0].Kids))
		for _, k := range parents[0].Kids {
			got = append(got, k.Title)
		}
		want := []string{"own", "builtin-other"}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("Preload(Kids) 可见子行=%v, want %v", got, want)
		}
	})

	t.Run("belongs-to Preload 纳入内置行", func(t *testing.T) {
		bp := p466BParent{OwnerID: 7, Builtin: false, Name: "p-own"}
		bShared := p466BParent{OwnerID: 8, Builtin: true, Name: "p-builtin"}
		bSecret := p466BParent{OwnerID: 8, Builtin: false, Name: "p-secret"}
		insertScoperRows(t, db, &bp, &bShared, &bSecret)
		cOwn := p466BChild{OwnerID: 7, ParentID: bp.ID, Title: "c->own"}
		cShared := p466BChild{OwnerID: 7, ParentID: bShared.ID, Title: "c->builtin"}
		cSecret := p466BChild{OwnerID: 7, ParentID: bSecret.ID, Title: "c->secret"}
		insertScoperRows(t, db, &cOwn, &cShared, &cSecret)

		var kids []p466BChild
		if err := db.Scopes(ruleChild.Scope(sub)).Preload("Parent").
			Where("p466b_children.title LIKE ?", "c->%").Order("p466b_children.id").Find(&kids).Error; err != nil {
			t.Fatalf("Preload 查询失败: %v", err)
		}
		byTitle := map[string]p466BChild{}
		for _, k := range kids {
			byTitle[k.Title] = k
		}
		if p := byTitle["c->own"].Parent; p == nil || p.Name != "p-own" {
			t.Errorf("同 owner 父行应加载, got %+v", p)
		}
		if p := byTitle["c->builtin"].Parent; p == nil || p.Name != "p-builtin" {
			t.Errorf("内置父行应加载, got %+v", p)
		}
		if p := byTitle["c->secret"].Parent; p != nil {
			t.Errorf("他租户非内置父行应被拦下, got %+v", *p)
		}
	})
}

// TestScope_PreloadUnrelatedOwnerColumnFailClosed：关联目标表不带同名列 owner
// （owner_uid）时 Preload 关联行 fail-closed（nil），不当全量读出。
func TestScope_PreloadUnrelatedOwnerColumnFailClosed(t *testing.T) {
	db := newScoperPreloadDB(t)
	asset := sAsset{OwnerUID: 99, Secret: "owner-99-asset-secret"}
	insertScoperRows(t, db, &asset)
	link := sLink{OwnerID: 7, AssetID: asset.ID}
	insertScoperRows(t, db, &link)

	rule := NewRule[sLink]("owner_id", func(l sLink) int64 { return l.OwnerID })
	sub := Subject{UID: 7}

	// 对照：不挂 Scope 时关联可加载。
	var raw []sLink
	if err := db.Preload("Asset").Find(&raw).Error; err != nil {
		t.Fatalf("对照 Preload 查询失败: %v", err)
	}
	if len(raw) != 1 || raw[0].Asset == nil || raw[0].Asset.Secret == "" {
		t.Fatalf("对照种子不符: %+v", raw)
	}

	var links []sLink
	if err := db.Scopes(rule.Scope(sub)).Preload("Asset").Find(&links).Error; err != nil {
		t.Fatalf("Preload 查询失败: %v", err)
	}
	if len(links) != 1 {
		t.Fatalf("主查询应得 1 行, got %d", len(links))
	}
	if links[0].Asset != nil {
		t.Fatalf("目标表不带同名列 owner 时 Preload 关联应 fail-closed 为 nil, got %+v", *links[0].Asset)
	}
}

// TestScope_PreloadComposesCallerConditions：调用方 Preload 条件（含 OR）与可见性
// 谓词以 AND 组合，不得把谓词 OR 化或绕过。
func TestScope_PreloadComposesCallerConditions(t *testing.T) {
	db := newScoperPreloadDB(t)
	mine := p466Parent{OwnerID: 7, Name: "mine-parent"}
	insertScoperRows(t, db, &mine)
	own := p466Child{OwnerID: 7, ParentID: mine.ID, Title: "mine"}
	cross := p466Child{OwnerID: 8, ParentID: mine.ID, Title: "secret"}
	insertScoperRows(t, db, &own, &cross)

	rule := NewRule[p466Parent]("owner_id", func(p p466Parent) int64 { return p.OwnerID })
	sub := Subject{UID: 7}

	t.Run("OR 条件不得绕过谓词", func(t *testing.T) {
		var parents []p466Parent
		if err := db.Scopes(rule.Scope(sub)).Preload("Kids", "title = ? OR title = ?", "mine", "secret").
			Find(&parents).Error; err != nil {
			t.Fatalf("Preload 查询失败: %v", err)
		}
		if len(parents) != 1 {
			t.Fatalf("主查询应得 1 行, got %d", len(parents))
		}
		got := p466KidTitles(parents[0].Kids)
		if len(got) != 1 || got[0] != "mine" {
			t.Fatalf("OR 调用方条件与谓词组合后应只剩 mine, got %v", got)
		}
	})

	t.Run("普通调用方条件照常生效", func(t *testing.T) {
		var parents []p466Parent
		if err := db.Scopes(rule.Scope(sub)).Preload("Kids", "title = ?", "mine").
			Find(&parents).Error; err != nil {
			t.Fatalf("Preload 查询失败: %v", err)
		}
		if len(parents) != 1 {
			t.Fatalf("主查询应得 1 行, got %d", len(parents))
		}
		got := p466KidTitles(parents[0].Kids)
		if len(got) != 1 || got[0] != "mine" {
			t.Fatalf("调用方条件 title=mine 应命中 mine, got %v", got)
		}
	})
}
