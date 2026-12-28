package tenant

// 子查询的租户上下文引导（#451）。

import (
	"context"

	"gorm.io/gorm"
)

// Subquery 以给定 ctx 为**子查询链**注入租户上下文并执行 build（#451）：
// 返回 build(db.WithContext(ctx)) 构造的未执行子查询链，可直接作占位实参
// 传给外层（db.Where("id IN (?)", sub)）。
//
// # 为什么需要它
//
// gorm 渲染 *gorm.DB 占位实参时（statement.AddVar 的 getInstance 分支）用
// 全新 Statement 现场执行内层链，且**不回传内层错误**：直接从根 db 建子链
// （db.Model(&T{}).Select("id")，ctx 无租户）时内层租户回调以 ErrNoTenant
// 失败 → 子查询体为空 → 外层 SQL 退化成 IN ()、外层 err=nil 返回 0 行
// （安全侧 fail-closed，但静默无信号，违反本包「绝不静默」契约）。
// 子查询链必须自带租户上下文（db.WithContext(ctx)）：正确形态见下例。
//
// # 用法
//
//	ctx := tenant.NewContext(context.Background(), "acme")
//	sub := tenant.Subquery(ctx, db, func(tx *gorm.DB) *gorm.DB {
//		return tx.Model(&Parent{}).Select("id").Where("code = ?", 2)
//	})
//	err := db.WithContext(ctx).Where("id IN (?)", sub).Find(&rows).Error
//
// ctx 同时供内层谓词注入与外层使用（调用方仍须给外层链 WithContext(ctx)，
// 保持既有显式纪律不变）。
//
// # fail-fast
//
// ctx 既未声明租户（FromContext 失败）又未 WithoutScope 时，本函数**构造期
// panic**（仓规总则①：干活前先确认前置条件）——把「内层 ErrNoTenant 被 gorm
// 吞掉、外层静默 0 行」的静默错误变成构造期显式失败。db 为 nil 或 build 为
// nil 同样 panic。ctx 带 WithoutScope 时放行（内层同样跳过谓词，逃生门语义
// 一致）。
func Subquery(ctx context.Context, db *gorm.DB, build func(tx *gorm.DB) *gorm.DB) *gorm.DB {
	if db == nil {
		panic("gormx/tenant: Subquery 需要非 nil *gorm.DB（fail-fast，仓规总则①）")
	}
	if build == nil {
		panic("gormx/tenant: Subquery 需要非 nil build 函数（fail-fast，仓规总则①）")
	}
	if !ScopeSkipped(ctx) {
		if _, ok := FromContext(ctx); !ok {
			panic("gormx/tenant: Subquery 的 ctx 未声明租户——子查询链必须自带租户上下文" +
				"（tenant.NewContext / tenant.WithoutScope）；否则内层 ErrNoTenant 会被 gorm 渲染层吞掉、" +
				"子查询退化为 IN ()（#451，fail-fast，仓规总则①）")
		}
	}
	return build(db.WithContext(ctx))
}
