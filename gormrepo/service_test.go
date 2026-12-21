package gormrepo

import (
	"context"

	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"github.com/oekit/gormx"
	"github.com/oekit/gormx/crud"

	"github.com/glebarez/sqlite"
	bizerrors "github.com/oekit/pkg/errors"
	"github.com/oekit/pkg/pagination"
	"gorm.io/gorm"
)

// setupServiceTestDB creates a fresh sqlite DB with the testUser table.
func setupServiceTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if err := db.AutoMigrate(&testUser{}); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return db
}

// userCreateReq / userUpdateReq are the request DTOs used in tests.
type userCreateReq struct {
	Name  string `json:"name"`
	Age   int    `json:"age"`
	Email string `json:"email"`
}

type userUpdateReq struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// auditedUser / auditUserIDCtxKey 用于 SetUpdateColumns + AuditPlugin 的
// 审计列落库回归测试（#268）：用户 ID 经 context 传入，区分 create/update。
type auditedUser struct {
	gormx.AuditModel
	Name string `gorm:"size:100"`
}

type auditedCreateReq struct{ Name string }
type auditedUpdateReq struct{ Name string }

type auditUserIDCtxKey struct{}

// --- crud.NewBaseService + Set* setters ---

// TestNewBaseService verifies the constructor and that the Set* setters
// are chainable (return the receiver for fluent API).
func TestNewBaseService(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo)
	if svc == nil {
		t.Fatal("expected non-nil service")
	}

	// Verify the chainable Set* setters.
	svc.SetToEntity(func(r *userCreateReq) *testUser {
		return &testUser{Name: r.Name, Age: r.Age, Email: r.Email}
	}).SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
		e.Name = r.Name
		e.Email = r.Email
	})
}

// --- Create ---

// TestBaseService_Create_HappyPath covers the happy path: toEntity
// converts the request, repo.Create persists, no hooks.
func TestBaseService_Create_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser {
			return &testUser{Name: r.Name, Age: r.Age, Email: r.Email}
		})

	got, err := svc.Create(context.Background(), &userCreateReq{Name: "alice", Age: 30, Email: "a@e.com"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got.ID == 0 {
		t.Error("expected ID populated after Create")
	}
	if got.Name != "alice" {
		t.Errorf("expected name=alice, got %q", got.Name)
	}
}

// TestBaseService_Create_NilToEntity covers the path where toEntity
// is not set. Create should return an error to prevent zero-value inserts.
func TestBaseService_Create_NoToEntity(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	type simpleEntity struct {
		ID   int64 `gorm:"primaryKey;autoIncrement"`
		Note string
	}
	if migrateErr := db.AutoMigrate(&simpleEntity{}); migrateErr != nil {
		t.Fatalf("migrate: %v", err)
	}
	repo := NewGormRepository[simpleEntity, int64](db)
	svc := crud.NewBaseService[simpleEntity, int64, userCreateReq, userUpdateReq](repo)
	// No SetToEntity — Create should fail with a clear error.

	_, err = svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if err == nil {
		t.Fatal("expected error when toEntity is not set")
	}
	if !strings.Contains(err.Error(), "toEntity") {
		t.Errorf("expected error about toEntity, got: %s", err.Error())
	}
}

// TestBaseService_Create_BeforeCreateError covers the path where the
// beforeCreate hook returns an error. The repo.Create must NOT be called.
func TestBaseService_Create_BeforeCreateError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	beforeErr := errors.New("validation failed")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} }).
		SetBeforeCreate(func(_ context.Context, _ *userCreateReq, _ *testUser) error {
			return beforeErr
		})

	_, err := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if !errors.Is(err, beforeErr) {
		t.Errorf("expected beforeErr, got %v", err)
	}
}

// TestBaseService_Create_AfterCreateError covers the path where the
// afterCreate hook returns an error AFTER successful Create.
func TestBaseService_Create_AfterCreateError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	afterErr := errors.New("publish failed")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} }).
		SetAfterCreate(func(_ context.Context, _ *testUser) error {
			return afterErr
		})

	_, err := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if !errors.Is(err, afterErr) {
		t.Errorf("expected afterErr, got %v", err)
	}
}

// TestBaseService_Create_RepoError covers the path where repo.Create
// returns an error.
func TestBaseService_Create_RepoError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	// No SetToEntity → new(T) has all zero values. With Name required,
	// GORM will reject. We use a closed DB to force a different
	// error path that's not type-dependent.
	sqlDB, _ := db.DB()
	_ = sqlDB.Close()

	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} })

	_, err := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if err == nil {
		t.Fatal("expected error from closed DB, got nil")
	}
}

// --- Get ---

// TestBaseService_Get_HappyPath covers the happy path.
func TestBaseService_Get_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "alice"})

	got, err := svc.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.ID != created.ID {
		t.Errorf("expected ID=%d, got %d", created.ID, got.ID)
	}
}

// TestBaseService_Get_NotFound covers the "not found" branch — must
// return a *bizerrors.BizError with HTTP 404.
func TestBaseService_Get_NotFound(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo)

	_, err := svc.Get(context.Background(), 9999)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var be *bizerrors.BizError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BizError, got %T: %v", err, err)
	}
	if be.BizCode != 404 || be.HTTPCode != 404 {
		t.Errorf("expected biz/http 404, got biz=%d http=%d", be.BizCode, be.HTTPCode)
	}
}

// --- GetOne ---

// TestBaseService_GetOne_HappyPath covers the GetOne happy path.
func TestBaseService_GetOne_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	_, _ = svc.Create(context.Background(), &userCreateReq{Name: "alice"})

	got, err := svc.GetOne(context.Background(), crud.NewQuery().Where("name", "=", "alice"))
	if err != nil {
		t.Fatalf("GetOne: %v", err)
	}
	if got.Name != "alice" {
		t.Errorf("expected name=alice, got %q", got.Name)
	}
}

// TestBaseService_GetOne_NotFound covers the "not found" branch.
func TestBaseService_GetOne_NotFound(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo)

	_, err := svc.GetOne(context.Background(), crud.NewQuery().Where("name", "=", "nobody"))
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	var be *bizerrors.BizError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BizError, got %T", err)
	}
	if be.BizCode != 404 || be.HTTPCode != 404 {
		t.Errorf("expected biz/http 404, got biz=%d http=%d", be.BizCode, be.HTTPCode)
	}
}

// --- List ---

// TestBaseService_List_HappyPath covers the List happy path. 未分页（nil Query）
// 时 Page/PageSize 为 0（诚实字段：不假装默认 Page=1/PageSize=20 误导调用方）。
func TestBaseService_List_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	// Insert 3 users.
	for _, name := range []string{"a", "b", "c"} {
		_, _ = svc.Create(context.Background(), &userCreateReq{Name: name, Age: 20})
	}

	resp, err := svc.List(context.Background(), nil)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if resp.Total != 3 {
		t.Errorf("expected total=3, got %d", resp.Total)
	}
	if len(resp.Items) != 3 {
		t.Errorf("expected 3 items, got %d", len(resp.Items))
	}
	// 未分页：Page/PageSize = 0 表示"未分页"（诚实字段，回归测试：
	// 此前假装 Page=1/PageSize=20，让调用方误以为全量数据是有界结果）。
	if resp.Page != 0 || resp.PageSize != 0 {
		t.Errorf("expected unpaginated page=0, pageSize=0, got page=%d, pageSize=%d", resp.Page, resp.PageSize)
	}
}

// TestBaseService_List_NilPageHonestFields 回归测试：q 非 nil 但未调用 Page()
// 时，同样视为未分页（Page/PageSize=0）。
func TestBaseService_List_NilPageHonestFields(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} })

	for _, name := range []string{"a", "b"} {
		_, _ = svc.Create(context.Background(), &userCreateReq{Name: name})
	}

	resp, err := svc.List(context.Background(), crud.NewQuery().Where("name", "=", "a"))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if resp.Page != 0 || resp.PageSize != 0 {
		t.Errorf("expected unpaginated page=0, pageSize=0, got page=%d, pageSize=%d", resp.Page, resp.PageSize)
	}
	if resp.Total != 1 || len(resp.Items) != 1 {
		t.Errorf("expected 1 item, got total=%d items=%d", resp.Total, len(resp.Items))
	}
}

// TestBaseService_List_WithQuery covers the path where Query.GetPage
// returns non-default page settings.
func TestBaseService_List_WithQuery(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	for _, name := range []string{"a", "b", "c", "d", "e"} {
		_, _ = svc.Create(context.Background(), &userCreateReq{Name: name})
	}

	page := pagination.NewPageRequest(1, 2)
	resp, err := svc.List(context.Background(), crud.NewQuery().Page(1, 2))
	_ = page // keep reference for explicit page value
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if resp.Page != 1 || resp.PageSize != 2 {
		t.Errorf("expected page=1, pageSize=2, got %d/%d", resp.Page, resp.PageSize)
	}
	if len(resp.Items) != 2 {
		t.Errorf("expected 2 items, got %d", len(resp.Items))
	}
}

// TestBaseService_List_OverflowPageEchoFallsBack_Integration（#246）：
// 真库（sqlite）端到端钉住溢出页码的回显一致性——gormrepo 经
// PageRequest.Offset() 的乘法前溢出保护把溢出页码回退第一页
// （LIMIT 20 OFFSET 0），crud.Service.List 信封必须回显实际服务的页，
// 且内容就是第一页。此前信封自称 page=math.MaxInt 而内容是第一页
// （判据单源见 crud/service.go #246 注释，与 gormx.Paginate #233 同段）。
func TestBaseService_List_OverflowPageEchoFallsBack_Integration(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	ctx := context.Background()
	for i := 1; i <= 25; i++ {
		if _, err := svc.Create(ctx, &userCreateReq{Name: fmt.Sprintf("u%02d", i), Age: i}); err != nil {
			t.Fatalf("seed user %d: %v", i, err)
		}
	}

	t.Run("溢出页码回显第一页且内容为第一页", func(t *testing.T) {
		resp, err := svc.List(ctx, crud.NewQuery().Order("id ASC").Page(math.MaxInt, 20))
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if resp.Page != 1 {
			t.Errorf("溢出页码 %d 信封应回显实际服务的页 1, got %d", math.MaxInt, resp.Page)
		}
		if resp.PageSize != 20 || resp.Total != 25 || resp.Pages != 2 {
			t.Errorf("pageSize/total/pages = %d/%d/%d, want 20/25/2", resp.PageSize, resp.Total, resp.Pages)
		}
		if len(resp.Items) != 20 {
			t.Fatalf("items = %d, want 20（第一页内容）", len(resp.Items))
		}
		for i, item := range resp.Items {
			want := fmt.Sprintf("u%02d", i+1)
			if item.Name != want {
				t.Errorf("items[%d].Name = %q, want %q（必须是第一页，不是自称页码的内容）", i, item.Name, want)
			}
		}
	})

	// 对照（判据边界）：page=999999/pageSize=20 的 offset≈2e7 未溢出，仓储
	// 实际服务该页——25 行数据下该页为空集，信封照实回显请求页码。
	// 溢出回退只在 Offset() 真正回退第一页时触发（乘法前判）。
	t.Run("未溢出的越界页码照实回显空集页", func(t *testing.T) {
		resp, err := svc.List(ctx, crud.NewQuery().Order("id ASC").Page(999999, 20))
		if err != nil {
			t.Fatalf("List: %v", err)
		}
		if resp.Page != 999999 {
			t.Errorf("未溢出的越界页码 999999 应照实回显, got %d", resp.Page)
		}
		if len(resp.Items) != 0 {
			t.Errorf("越界空集页 items = %d, want 0", len(resp.Items))
		}
		if resp.Total != 25 || resp.Pages != 2 {
			t.Errorf("total/pages = %d/%d, want 25/2", resp.Total, resp.Pages)
		}
	})
}

// --- Update ---

// TestBaseService_Update_HappyPath covers the Update happy path.
func TestBaseService_Update_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} }).
		SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
			e.Name = r.Name
			e.Email = r.Email
		})

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "alice", Age: 20})

	updated, err := svc.Update(context.Background(), created.ID, &userUpdateReq{Name: "alice-2", Email: "new@e.com"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "alice-2" {
		t.Errorf("expected name=alice-2, got %q", updated.Name)
	}
}

// TestBaseService_Update_NotFound covers the path where the ID
// doesn't exist.
func TestBaseService_Update_NotFound(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo)

	_, err := svc.Update(context.Background(), 9999, &userUpdateReq{Name: "x"})
	var be *bizerrors.BizError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BizError, got %T: %v", err, err)
	}
	if be.BizCode != 404 || be.HTTPCode != 404 {
		t.Errorf("expected biz/http 404, got biz=%d http=%d", be.BizCode, be.HTTPCode)
	}
}

// TestBaseService_Update_BeforeUpdateError covers the path where
// the beforeUpdateTx hook errors before the repo.Update.
func TestBaseService_Update_BeforeUpdateError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	beforeErr := errors.New("validation failed")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} }).
		SetBeforeUpdateTx(func(_ context.Context, _ int64, _ *userUpdateReq, _ *testUser, _ crud.Repository[testUser, int64]) error {
			return beforeErr
		})

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	_, err := svc.Update(context.Background(), created.ID, &userUpdateReq{Name: "y"})
	if !errors.Is(err, beforeErr) {
		t.Errorf("expected beforeErr, got %v", err)
	}
}

// TestBaseService_Update_NoUpdateEntity 回归测试：忘记 SetUpdateEntity 时
// Update 必须返回错误（与 Create 的 SetToEntity 约束对称）——
// 此前会静默执行一次无变更的 Save 并"成功"。
func TestBaseService_Update_NoUpdateEntity(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name, Age: r.Age, Email: r.Email} })

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "alice", Age: 20})

	_, err := svc.Update(context.Background(), created.ID, &userUpdateReq{Name: "bob"})
	if err == nil {
		t.Fatal("expected error when updateEntity is not set, got nil")
	}
	if !strings.Contains(err.Error(), "updateEntity") {
		t.Errorf("expected error about updateEntity, got: %s", err.Error())
	}

	// 记录未被静默修改
	got, getErr := svc.Get(context.Background(), created.ID)
	if getErr != nil {
		t.Fatalf("Get after failed Update: %v", getErr)
	}
	if got.Name != "alice" {
		t.Errorf("expected name unchanged (alice), got %q", got.Name)
	}
}

// --- Delete ---

// TestBaseService_Delete_HappyPath covers the Delete happy path.
func TestBaseService_Delete_HappyPath(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} })

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "alice"})

	if err := svc.Delete(context.Background(), created.ID); err != nil {
		t.Errorf("Delete: %v", err)
	}
	if _, err := svc.Get(context.Background(), created.ID); err == nil {
		t.Error("expected error after delete, got nil")
	}
}

// TestBaseService_Delete_BeforeDeleteError covers the path where
// the beforeDeleteTx hook errors.
func TestBaseService_Delete_BeforeDeleteError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	beforeErr := errors.New("permission denied")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} }).
		SetBeforeDeleteTx(func(_ context.Context, _ int64, _ crud.Repository[testUser, int64]) error {
			return beforeErr
		})

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if err := svc.Delete(context.Background(), created.ID); !errors.Is(err, beforeErr) {
		t.Errorf("expected beforeErr, got %v", err)
	}
	// Verify the record was NOT deleted.
	if _, err := svc.Get(context.Background(), created.ID); err != nil {
		t.Errorf("expected record to still exist, got error: %v", err)
	}
}

// TestBaseService_Delete_AfterDeleteError covers the path where
// the afterDeleteTx hook errors AFTER the repo.Delete.
func TestBaseService_Delete_AfterDeleteError(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	afterErr := errors.New("audit log failed")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser { return &testUser{Name: r.Name} }).
		SetAfterDeleteTx(func(_ context.Context, _ int64, _ crud.Repository[testUser, int64]) error {
			return afterErr
		})

	created, _ := svc.Create(context.Background(), &userCreateReq{Name: "x"})
	if err := svc.Delete(context.Background(), created.ID); !errors.Is(err, afterErr) {
		t.Errorf("expected afterErr, got %v", err)
	}
}

// TestBaseService_Delete_NotFound（#60）：记录不存在 → not-found（默认 404），
// 不再静默成功；afterDeleteTx 只在实际删除后执行。
func TestBaseService_Delete_NotFound(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	afterRan := false
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetAfterDeleteTx(func(_ context.Context, _ int64, _ crud.Repository[testUser, int64]) error {
			afterRan = true
			return nil
		})

	err := svc.Delete(context.Background(), 9999)
	if err == nil {
		t.Fatal("expected not-found error for missing id, got nil（负例：不再静默成功）")
	}
	var be *bizerrors.BizError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BizError, got %T: %v", err, err)
	}
	if be.BizCode != 404 {
		t.Errorf("expected BizCode 404, got %d", be.BizCode)
	}
	if !errors.Is(err, crud.ErrNotFound) {
		t.Errorf("not-found 链应保留 crud.ErrNotFound，got %v", err)
	}
	if afterRan {
		t.Error("afterDelete 不应在删除 0 行时执行")
	}
}

// TestBaseService_Update_ImmutableColumns（#61）：SetUpdateColumns 列白名单
// 透传 repo.Update——updateEntity 改到的 immutable 列（email）不落库。
func TestBaseService_Update_ImmutableColumns(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetToEntity(func(r *userCreateReq) *testUser {
			return &testUser{Name: r.Name, Age: r.Age, Email: r.Email}
		}).
		SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
			e.Name = r.Name
			e.Email = r.Email // email immutable：写入时被白名单挡下
		}).
		SetUpdateColumns("name")

	created, err := svc.Create(context.Background(), &userCreateReq{Name: "alice", Age: 20, Email: "a@e.com"})
	if err != nil {
		t.Fatal(err)
	}

	updated, err := svc.Update(context.Background(), created.ID, &userUpdateReq{Name: "alice-2", Email: "evil@e.com"})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if updated.Name != "alice-2" {
		t.Errorf("白名单内 name 应更新，got %q", updated.Name)
	}

	got, err := svc.Get(context.Background(), created.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Email != "a@e.com" {
		t.Errorf("immutable 列 email 不得覆写，got %q", got.Email)
	}
}

// TestBaseService_Update_AuditColumnWithSelectWhitelist 回归（#268）：
// SetUpdateColumns("name") 使 repo.Update 走 db.Select(cols).Updates(entity)
// ——SET 列表只含白名单列，AuditPlugin 改了实体的 UpdatedBy 也被静默剔除
// （审计链系统性空洞且无日志）。修复后插件把审计列追加进 Statement.Selects，
// updated_by 必须落库。
func TestBaseService_Update_AuditColumnWithSelectWhitelist(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	if useErr := db.Use(gormx.NewAuditPlugin(func(ctx context.Context) int64 {
		v, _ := ctx.Value(auditUserIDCtxKey{}).(int64)
		return v
	})); useErr != nil {
		t.Fatalf("use audit plugin: %v", useErr)
	}
	if migErr := db.AutoMigrate(&auditedUser{}); migErr != nil {
		t.Fatalf("migrate: %v", migErr)
	}

	repo := NewGormRepository[auditedUser, int64](db)
	svc := crud.NewBaseService[auditedUser, int64, auditedCreateReq, auditedUpdateReq](repo).
		SetToEntity(func(r *auditedCreateReq) *auditedUser {
			return &auditedUser{Name: r.Name}
		}).
		SetUpdateEntity(func(e *auditedUser, r *auditedUpdateReq) {
			e.Name = r.Name
		}).
		SetUpdateColumns("name")

	createCtx := context.WithValue(context.Background(), auditUserIDCtxKey{}, int64(10))
	created, err := svc.Create(createCtx, &auditedCreateReq{Name: "audit"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	updateCtx := context.WithValue(context.Background(), auditUserIDCtxKey{}, int64(20))
	if _, err := svc.Update(updateCtx, created.ID, &auditedUpdateReq{Name: "audit-2"}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	var got auditedUser
	if err := db.First(&got, created.ID).Error; err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got.Name != "audit-2" {
		t.Errorf("白名单内 name 应更新，got %q", got.Name)
	}
	if got.CreatedBy != 10 {
		t.Errorf("created_by = %d, want 10", got.CreatedBy)
	}
	if got.UpdatedBy != 20 {
		t.Errorf("SetUpdateColumns 白名单把审计列静默剔除：updated_by=%d, want 20", got.UpdatedBy)
	}
}

// TestBaseService_WithErrMapper_Integration（#62）：消费方码表（40401 类）
// 经 WithErrMapper 直通，不再需要逐处哨兵/错误码翻译。
func TestBaseService_WithErrMapper_Integration(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo,
		crud.WithErrMapper(func(err error) error {
			if errors.Is(err, crud.ErrNotFound) {
				return bizerrors.NewBizErrorWithStatus(40401, 404, "user not found")
			}
			return err
		}),
	)

	_, err := svc.Get(context.Background(), 9999)
	var be *bizerrors.BizError
	if !errors.As(err, &be) {
		t.Fatalf("expected *BizError, got %T: %v", err, err)
	}
	if be.BizCode != 40401 {
		t.Errorf("expected BizCode 40401（消费方码表），got %d", be.BizCode)
	}
}

// TestBaseService_WithErrMapper_DuplicateStaysDuplicate 回归（#160）：
// 装配只替换 not-found 的 WithErrMapper 后，唯一键冲突必须保持 duplicate
// 语义——不得被替换成 not-found 404，且 gormx.IsUniqueViolation 判定仍为
// true。
func TestBaseService_WithErrMapper_DuplicateStaysDuplicate(t *testing.T) {
	db := setupServiceTestDB(t)
	if err := db.Exec("CREATE UNIQUE INDEX ux_test_users_email ON test_users(email)").Error; err != nil {
		t.Fatalf("create unique index: %v", err)
	}
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo,
		crud.WithErrMapper(func(err error) error {
			if errors.Is(err, crud.ErrNotFound) {
				return bizerrors.NewBizErrorWithStatus(40401, 404, "user not found")
			}
			return err
		}),
	).SetToEntity(func(r *userCreateReq) *testUser {
		return &testUser{Name: r.Name, Age: r.Age, Email: r.Email}
	})

	ctx := context.Background()
	if _, err := svc.Create(ctx, &userCreateReq{Name: "a", Age: 20, Email: "dup@e.com"}); err != nil {
		t.Fatalf("first Create: %v", err)
	}
	_, err := svc.Create(ctx, &userCreateReq{Name: "b", Age: 21, Email: "dup@e.com"})
	if err == nil {
		t.Fatal("duplicate Create must fail")
	}
	if !gormx.IsUniqueViolation(err) {
		t.Fatalf("IsUniqueViolation = false（#160 复发：错误被换成 not-found 后判据失效），err = %v", err)
	}
	var be *bizerrors.BizError
	if errors.As(err, &be) {
		t.Errorf("duplicate 不得被映射器换成 not-found BizError，got %v", err)
	}

	// 对照：not-found 路径仍被替换成消费方码表（只换 not-found 的另一半契约）
	_, err = svc.Get(ctx, 99999)
	if !errors.As(err, &be) || be.BizCode != 40401 {
		t.Fatalf("not-found 应替换为消费方码表 40401，got %v", err)
	}
}

// --- Repository: PaginateList (package-level helper) ---

// TestPaginateList_HappyPath covers the package-level PaginateList
// helper (was at 0% before this commit).
func TestPaginateList_HappyPath(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	for _, name := range []string{"a", "b", "c"} {
		_ = NewGormRepository[testUser, int64](db).Create(ctx, &testUser{Name: name, Age: 20})
	}

	req := pagination.NewPageRequest(1, 2)
	resp, err := PaginateList[testUser](db.Model(&testUser{}), req, crud.NewQuery().Where("name", "=", "a"))
	if err != nil {
		t.Fatalf("PaginateList: %v", err)
	}
	if resp.Total < 1 {
		t.Errorf("expected total>=1, got %d", resp.Total)
	}
	if resp.Page != 1 || resp.PageSize != 2 {
		t.Errorf("expected page=1, pageSize=2, got page=%d, pageSize=%d", resp.Page, resp.PageSize)
	}
}

// TestPaginateList_NilQuery covers the path where Query is nil —
// the function must still work (delegates to db directly).
func TestPaginateList_NilQuery(t *testing.T) {
	db := setupTestDB(t)
	ctx := context.Background()

	_ = NewGormRepository[testUser, int64](db).Create(ctx, &testUser{Name: "a"})

	req := pagination.NewPageRequest(1, 10)
	resp, err := PaginateList[testUser](db.Model(&testUser{}), req, nil)
	if err != nil {
		t.Fatalf("PaginateList: %v", err)
	}
	if resp.Total < 1 {
		t.Errorf("expected total>=1, got %d", resp.Total)
	}
}

// TestBaseService_List_PagesPopulated 钉住 2026-09-06 修复:分页结果必须填
// Pages(ceil(total/pageSize)),原实现漏填导致 crudh 列表 API pages 恒 0。
func TestBaseService_List_PagesPopulated(t *testing.T) {
	db := setupTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	svc := crud.NewBaseService[testUser, int64, map[string]any, map[string]any](repo)
	ctx := context.Background()
	for i := 0; i < 5; i++ {
		if err := repo.Create(ctx, &testUser{Name: "u", Age: i}); err != nil {
			t.Fatal(err)
		}
	}

	resp, err := svc.List(ctx, crud.NewQuery().Where("name", "=", "u").Page(1, 2))
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if resp.Pages != 3 {
		t.Errorf("Pages = %d, want 3 (total=5, pageSize=2)", resp.Pages)
	}
	if resp.Total != 5 || resp.Page != 1 || resp.PageSize != 2 {
		t.Errorf("pagination fields wrong: total=%d page=%d pageSize=%d", resp.Total, resp.Page, resp.PageSize)
	}

	// 未分页:Pages 与 Page/PageSize 一致保持 0
	full, err := svc.List(ctx, nil)
	if err != nil {
		t.Fatalf("List full: %v", err)
	}
	if full.Pages != 0 || full.Page != 0 || full.PageSize != 0 {
		t.Errorf("unpaged Pages/Page/PageSize = %d/%d/%d, want 0/0/0", full.Pages, full.Page, full.PageSize)
	}
}

// TestBaseService_Update_TxPath_AfterUpdateRollsBack 回归：
// repo 实现 TxRepository 时 Update 走"事务 + 行锁读"。afterUpdateTx 钩子失败
// 必须整体回滚——钩子不得在提交后执行，避免"钩子报错但写已提交"误导调用方。
func TestBaseService_Update_TxPath_AfterUpdateRollsBack(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	seed := &testUser{Name: "before", Email: "b@t.com", Age: 1}
	if err := repo.Create(context.Background(), seed); err != nil {
		t.Fatal(err)
	}

	afterErr := errors.New("after hook failed")
	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
			e.Name = r.Name
		}).
		SetAfterUpdateTx(func(ctx context.Context, e *testUser, _ crud.Repository[testUser, int64]) error {
			return afterErr
		})

	if _, err := svc.Update(context.Background(), seed.ID, &userUpdateReq{Name: "changed"}); !errors.Is(err, afterErr) {
		t.Fatalf("expected afterErr, got %v", err)
	}

	got, err := repo.GetByID(context.Background(), seed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "before" {
		t.Errorf("update must be rolled back when afterUpdateTx fails, got Name=%q", got.Name)
	}
}

// TestBaseService_Update_TxPath_Commits 事务路径的正常提交。
func TestBaseService_Update_TxPath_Commits(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)
	seed := &testUser{Name: "old", Email: "o@t.com", Age: 2}
	if err := repo.Create(context.Background(), seed); err != nil {
		t.Fatal(err)
	}

	svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
		SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
			e.Name = r.Name
		})

	got, err := svc.Update(context.Background(), seed.ID, &userUpdateReq{Name: "new"})
	if err != nil {
		t.Fatal(err)
	}
	if got.Name != "new" {
		t.Errorf("in-tx entity = %q, want new", got.Name)
	}
	reloaded, err := repo.GetByID(context.Background(), seed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Name != "new" {
		t.Errorf("persisted Name = %q, want new", reloaded.Name)
	}
}

// TestGormRepository_RunInTx_Rollback RunInTx 基础语义：fn 失败回滚。
func TestGormRepository_RunInTx_Rollback(t *testing.T) {
	db := setupServiceTestDB(t)
	repo := NewGormRepository[testUser, int64](db)

	if err := repo.RunInTx(context.Background(), func(inner crud.Repository[testUser, int64]) error {
		if err := inner.Create(context.Background(), &testUser{Name: "tx", Email: "tx@t.com", Age: 1}); err != nil {
			return err
		}
		return errors.New("abort")
	}); err == nil {
		t.Fatal("expected error")
	}

	var count int64
	db.Model(&testUser{}).Where("name = ?", "tx").Count(&count)
	if count != 0 {
		t.Errorf("tx rollback failed: %d rows persisted", count)
	}
}

// nonTxRepoWrapper 刻意屏蔽 TxRepository 接口，仅暴露 crud.Repository，
// 用于钉住非事务仓储在 Delete / Update 下的回退语义（#343）。
type nonTxRepoWrapper struct {
	inner crud.Repository[testUser, int64]
}

func (w nonTxRepoWrapper) GetByID(ctx context.Context, id int64) (*testUser, error) {
	return w.inner.GetByID(ctx, id)
}
func (w nonTxRepoWrapper) GetOne(ctx context.Context, q *crud.Query) (*testUser, error) {
	return w.inner.GetOne(ctx, q)
}
func (w nonTxRepoWrapper) GetByCondition(ctx context.Context, query any, args ...any) (*testUser, error) {
	return w.inner.GetByCondition(ctx, query, args...)
}
func (w nonTxRepoWrapper) List(ctx context.Context, q *crud.Query) ([]testUser, int64, error) {
	return w.inner.List(ctx, q)
}
func (w nonTxRepoWrapper) Exists(ctx context.Context, q *crud.Query) (bool, error) {
	return w.inner.Exists(ctx, q)
}
func (w nonTxRepoWrapper) Count(ctx context.Context, q *crud.Query) (int64, error) {
	return w.inner.Count(ctx, q)
}
func (w nonTxRepoWrapper) Create(ctx context.Context, entity *testUser) error {
	return w.inner.Create(ctx, entity)
}
func (w nonTxRepoWrapper) BatchCreate(ctx context.Context, entities []*testUser, batchSize int) error {
	return w.inner.BatchCreate(ctx, entities, batchSize)
}
func (w nonTxRepoWrapper) Update(ctx context.Context, entity *testUser, opts ...crud.UpdateOption) (int64, error) {
	return w.inner.Update(ctx, entity, opts...)
}
func (w nonTxRepoWrapper) UpdateFields(ctx context.Context, id int64, fields map[string]any) (int64, error) {
	return w.inner.UpdateFields(ctx, id, fields)
}
func (w nonTxRepoWrapper) Delete(ctx context.Context, id int64) (int64, error) {
	return w.inner.Delete(ctx, id)
}
func (w nonTxRepoWrapper) BatchDelete(ctx context.Context, ids []int64) (int64, error) {
	return w.inner.BatchDelete(ctx, ids)
}

// TestBaseService_Delete_TxPath_AfterDeleteRollsBack 钉子测试（#343）：
// 支持 TxRepository 的仓储在 afterDelete 报错时整事务回滚、行仍在库中；
// 不支持 TxRepository 时保持原无事务行为（行已删）。
func TestBaseService_Delete_TxPath_AfterDeleteRollsBack(t *testing.T) {
	ctx := context.Background()

	t.Run("TxRepository：afterDelete 报错整事务回滚，行仍在库中", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "keep-alive", Email: "keep@t.com", Age: 18}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		afterErr := errors.New("after delete failed")
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetAfterDeleteTx(func(_ context.Context, _ int64, _ crud.Repository[testUser, int64]) error {
				return afterErr
			})

		if err := svc.Delete(ctx, seed.ID); !errors.Is(err, afterErr) {
			t.Fatalf("Delete err = %v, want %v", err, afterErr)
		}

		got, err := repo.GetByID(ctx, seed.ID)
		if err != nil {
			t.Fatalf("afterDeleteTx 报错后行必须仍在库中（事务回滚），GetByID err = %v", err)
		}
		if got.Name != "keep-alive" {
			t.Errorf("Name = %q, want keep-alive", got.Name)
		}
	})

	t.Run("非 TxRepository：保持原无事务回退行为", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "no-tx-del", Email: "notx@t.com", Age: 18}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		afterErr := errors.New("after delete no-tx failed")
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](nonTxRepoWrapper{inner: repo}).
			SetAfterDeleteTx(func(_ context.Context, _ int64, _ crud.Repository[testUser, int64]) error {
				return afterErr
			})

		if err := svc.Delete(ctx, seed.ID); !errors.Is(err, afterErr) {
			t.Fatalf("Delete err = %v, want %v", err, afterErr)
		}

		if _, err := repo.GetByID(ctx, seed.ID); !errors.Is(err, crud.ErrNotFound) {
			t.Fatalf("非 TxRepository 回退路径删除已提交，want ErrNotFound, got %v", err)
		}
	})
}

// TestBaseService_Update_TxHooks_SameTxVisibilityAndRollback 钉子测试（#344）：
// 验证 SetBeforeUpdateTx / SetAfterUpdateTx 拿到绑定同一事务的 txRepo：
//   - SetAfterUpdateTx 经 txRepo.GetByID 读到刚更新的新值；
//   - 经 txRepo.UpdateFields / Create 写同行与他行不阻塞；
//   - 钩子返回错误时，原更新与钩子内经 txRepo 所做写入一并回滚。
func TestBaseService_Update_TxHooks_SameTxVisibilityAndRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("SetAfterUpdateTx 读到新值、写同行不阻塞且提交落库", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "before", Email: "orig@t.com", Age: 10}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		var observedName string
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
				e.Name = r.Name
			}).
			SetAfterUpdateTx(func(ctx context.Context, entity *testUser, txRepo crud.Repository[testUser, int64]) error {
				inTx, err := txRepo.GetByID(ctx, entity.ID)
				if err != nil {
					return err
				}
				observedName = inTx.Name
				// 写同行不阻塞
				if _, err := txRepo.UpdateFields(ctx, entity.ID, map[string]any{"email": "hook@t.com"}); err != nil {
					return err
				}
				// 写他行同事务提交
				return txRepo.Create(ctx, &testUser{Name: "audit-commit", Email: "a@t.com", Age: 1})
			})

		if _, err := svc.Update(ctx, seed.ID, &userUpdateReq{Name: "after"}); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if observedName != "after" {
			t.Errorf("SetAfterUpdateTx 经 txRepo.GetByID 应读到新值 after, got %q", observedName)
		}
		got, err := repo.GetByID(ctx, seed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "after" || got.Email != "hook@t.com" {
			t.Errorf("expected name=after email=hook@t.com, got %+v", got)
		}
		exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", "audit-commit"))
		if err != nil || !exists {
			t.Errorf("同事务写入的派生行应已提交，exists=%v err=%v", exists, err)
		}
	})

	t.Run("SetAfterUpdateTx 报错：原更新与钩子内 txRepo 写入一起回滚", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "before", Email: "orig@t.com", Age: 10}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		hookErr := errors.New("after update tx failed")
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
				e.Name = r.Name
			}).
			SetAfterUpdateTx(func(ctx context.Context, entity *testUser, txRepo crud.Repository[testUser, int64]) error {
				inTx, err := txRepo.GetByID(ctx, entity.ID)
				if err != nil {
					return err
				}
				if inTx.Name != "should-rollback" {
					return fmt.Errorf("expected in-tx Name=should-rollback, got %q", inTx.Name)
				}
				if _, err := txRepo.UpdateFields(ctx, entity.ID, map[string]any{"email": "dirty@t.com"}); err != nil {
					return err
				}
				if err := txRepo.Create(ctx, &testUser{Name: "audit-rollback", Email: "r@t.com", Age: 1}); err != nil {
					return err
				}
				return hookErr
			})

		if _, err := svc.Update(ctx, seed.ID, &userUpdateReq{Name: "should-rollback"}); !errors.Is(err, hookErr) {
			t.Fatalf("Update err = %v, want %v", err, hookErr)
		}

		got, err := repo.GetByID(ctx, seed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "before" || got.Email != "orig@t.com" {
			t.Errorf("回滚后原行必须保持 before/orig@t.com, got %+v", got)
		}
		exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", "audit-rollback"))
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("钩子内经 txRepo 写入的他行必须随事务一并回滚")
		}
	})

	t.Run("SetBeforeUpdateTx 收到同一事务 txRepo 且后续报错一并回滚", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "before", Email: "orig@t.com", Age: 10}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		abortErr := errors.New("abort after beforeUpdateTx write")
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetUpdateEntity(func(e *testUser, r *userUpdateReq) {
				e.Name = r.Name
			}).
			SetBeforeUpdateTx(func(ctx context.Context, id int64, _ *userUpdateReq, _ *testUser, txRepo crud.Repository[testUser, int64]) error {
				if _, err := txRepo.GetByID(ctx, id); err != nil {
					return err
				}
				return txRepo.Create(ctx, &testUser{Name: "before-upd-sibling", Email: "bu@t.com", Age: 2})
			}).
			SetAfterUpdateTx(func(_ context.Context, _ *testUser, _ crud.Repository[testUser, int64]) error {
				return abortErr
			})

		if _, err := svc.Update(ctx, seed.ID, &userUpdateReq{Name: "mutated"}); !errors.Is(err, abortErr) {
			t.Fatalf("Update err = %v, want %v", err, abortErr)
		}

		got, err := repo.GetByID(ctx, seed.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Name != "before" {
			t.Errorf("原行应保持 before, got %q", got.Name)
		}
		exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", "before-upd-sibling"))
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("SetBeforeUpdateTx 经 txRepo 写入的行应随整事务回滚")
		}
	})
}

// TestBaseService_Delete_TxHooks_SameTxVisibilityAndRollback 钉子测试（#344）：
// 验证 SetBeforeDeleteTx / SetAfterDeleteTx 拿到绑定同一事务的 txRepo：
//   - SetAfterDeleteTx 经 txRepo.GetByID 观测到行已删除（ErrNotFound）；
//   - SetAfterDeleteTx 报错时，删除与钩子内经 txRepo 所做写入一并回滚、行恢复存在；
//   - SetBeforeDeleteTx 经 txRepo 所做写入在后续失败时随事务一并回滚。
func TestBaseService_Delete_TxHooks_SameTxVisibilityAndRollback(t *testing.T) {
	ctx := context.Background()

	t.Run("SetAfterDeleteTx 看到已删且报错时整体回滚恢复", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "del-target", Email: "del@t.com", Age: 20}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		hookErr := errors.New("after delete tx failed")
		var sawDeleted bool
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetAfterDeleteTx(func(ctx context.Context, id int64, txRepo crud.Repository[testUser, int64]) error {
				_, err := txRepo.GetByID(ctx, id)
				sawDeleted = errors.Is(err, crud.ErrNotFound)
				if createErr := txRepo.Create(ctx, &testUser{Name: "del-audit-rollback", Email: "da@t.com", Age: 1}); createErr != nil {
					return createErr
				}
				return hookErr
			})

		if err := svc.Delete(ctx, seed.ID); !errors.Is(err, hookErr) {
			t.Fatalf("Delete err = %v, want %v", err, hookErr)
		}
		if !sawDeleted {
			t.Error("SetAfterDeleteTx 内经 txRepo.GetByID 应观测到目标行已删除（ErrNotFound）")
		}
		got, err := repo.GetByID(ctx, seed.ID)
		if err != nil {
			t.Fatalf("SetAfterDeleteTx 报错后目标行应回滚恢复，got err=%v", err)
		}
		if got.Name != "del-target" {
			t.Errorf("restored Name = %q, want del-target", got.Name)
		}
		exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", "del-audit-rollback"))
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("SetAfterDeleteTx 经 txRepo 写入的审计行应随事务一并回滚")
		}
	})

	t.Run("SetBeforeDeleteTx / SetAfterDeleteTx 正常提交", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "del-ok", Email: "ok@t.com", Age: 20}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		var sawBefore, sawAfterDeleted bool
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetBeforeDeleteTx(func(ctx context.Context, id int64, txRepo crud.Repository[testUser, int64]) error {
				row, err := txRepo.GetByID(ctx, id)
				if err != nil {
					return err
				}
				sawBefore = row.Name == "del-ok"
				return txRepo.Create(ctx, &testUser{Name: "before-del-audit", Email: "bda@t.com", Age: 1})
			}).
			SetAfterDeleteTx(func(ctx context.Context, id int64, txRepo crud.Repository[testUser, int64]) error {
				_, err := txRepo.GetByID(ctx, id)
				sawAfterDeleted = errors.Is(err, crud.ErrNotFound)
				return txRepo.Create(ctx, &testUser{Name: "after-del-audit", Email: "ada@t.com", Age: 1})
			})

		if err := svc.Delete(ctx, seed.ID); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		if !sawBefore || !sawAfterDeleted {
			t.Errorf("sawBefore=%v sawAfterDeleted=%v, want true/true", sawBefore, sawAfterDeleted)
		}
		if _, err := repo.GetByID(ctx, seed.ID); !errors.Is(err, crud.ErrNotFound) {
			t.Errorf("目标行应已删除，got err=%v", err)
		}
		for _, name := range []string{"before-del-audit", "after-del-audit"} {
			exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", name))
			if err != nil || !exists {
				t.Errorf("同事务写入的 %q 应已提交，exists=%v err=%v", name, exists, err)
			}
		}
	})

	t.Run("SetBeforeDeleteTx 写入后报错：整事务回滚", func(t *testing.T) {
		db := setupServiceTestDB(t)
		repo := NewGormRepository[testUser, int64](db)
		seed := &testUser{Name: "del-abort", Email: "ab@t.com", Age: 20}
		if err := repo.Create(ctx, seed); err != nil {
			t.Fatal(err)
		}

		beforeErr := errors.New("before delete tx abort")
		svc := crud.NewBaseService[testUser, int64, userCreateReq, userUpdateReq](repo).
			SetBeforeDeleteTx(func(ctx context.Context, _ int64, txRepo crud.Repository[testUser, int64]) error {
				if err := txRepo.Create(ctx, &testUser{Name: "before-del-rollback", Email: "bdr@t.com", Age: 1}); err != nil {
					return err
				}
				return beforeErr
			})

		if err := svc.Delete(ctx, seed.ID); !errors.Is(err, beforeErr) {
			t.Fatalf("Delete err = %v, want %v", err, beforeErr)
		}
		if _, err := repo.GetByID(ctx, seed.ID); err != nil {
			t.Fatalf("目标行应未被删除，got err=%v", err)
		}
		exists, err := repo.Exists(ctx, crud.NewQuery().Where("name", "=", "before-del-rollback"))
		if err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Error("SetBeforeDeleteTx 写入的行必须随事务回滚")
		}
	})
}
