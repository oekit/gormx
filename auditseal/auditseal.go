// Package auditseal 把 GORM 审计行「密封」进 append-only 哈希链（防篡改留痕）。
//
// 2026-12-09：消费 oekit/pkg 的 auditchain 内核（纯计算）+ 宿主方言件（本包）。
// 内核文档明确「咨询锁 / 追加事务留宿主」，本包就是那个宿主件，且收成单源：
// 7 个服务仓此前都没有防篡改能力，若各写一份，canonical 字段序必然各自演化。
//
// # 双副本正确性
//
// 链必须是全序。MySQL 侧用 GET_LOCK 串行化「读链尾 → 计算 → 插入」全过程，
// 且三步**共用同一事务连接**（GET_LOCK 是连接级的，跨连接持锁等于没锁）。
// SQLite（单进程）不取锁。
//
// # canonical 单源纪律
//
// 写入与校验必须共享同一 Spec.Fields（字段序）。改字段序 = 从改动点起全部
// 假断，因此 Spec 应当由每个服务在自己的包里定义**一个**包级变量，写入与
// 校验共用它。
//
// # 存量行
//
// 启用前的历史行 chain_seq = 0（未密封）。链从第一批密封行的 seq=1 起算；
// 校验时若首行 prev 不等于 GenesisHash（说明前面有未密封历史行），自动改用
// WithAnchor(首行 prev) 锚定，既不做假断也不假装覆盖了历史。
//
// 生命周期: Experimental
package auditseal

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/oekit/logx"
	"github.com/oekit/pkg/auditchain"
	"gorm.io/gorm"
)

// Spec 把一个服务的审计模型适配成密封/校验所需的最小面。
type Spec[T any] struct {
	// Table 审计表名（仅允许字母数字下划线——它会被拼进 SQL）。
	Table string
	// Fields 行 → canonical 字段序。**写入与校验必须共用同一个值**。
	Fields func(*T) []string
	// Seq/PrevHash/Hash 读取行上的链字段。
	Seq      func(*T) int64
	PrevHash func(*T) string
	Hash     func(*T) string
	// Set 回填链字段。
	Set func(*T, int64, string, string)
}

var tableRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// auditLog 遵循 SDK 包延迟解析约定（调用方 SetDefault 后生效）。
var auditLog = logx.Delegating("gormx.auditseal")

func (s Spec[T]) validate() (*auditchain.Chain[*T], string, error) {
	if !tableRe.MatchString(s.Table) {
		return nil, "", fmt.Errorf("auditseal: 非法表名 %q", s.Table)
	}
	if s.Fields == nil || s.Set == nil || s.Seq == nil || s.PrevHash == nil || s.Hash == nil {
		return nil, "", errors.New("auditseal: Spec 字段不完整")
	}
	chain, err := auditchain.NewChain(s.Fields)
	if err != nil {
		return nil, "", err
	}
	return chain, s.Table + "_chain", nil
}

// Seal 计算并回填链字段，然后在**同一事务/连接**内插入。
//
// 调用方负责把 rows 交给本函数**代替**原来的 CreateInBatches。
func Seal[T any](ctx context.Context, db *gorm.DB, spec Spec[T], rows []*T) error {
	if len(rows) == 0 {
		return nil
	}
	if db == nil {
		return errors.New("auditseal: db 为 nil")
	}
	// nil 行元素预检：必须在事务与链锁之前 fail-fast——否则 Spec.Set/Fields 会
	// 解引用空指针 panic（gormx#492），且 MySQL 分支会先拿锁再 panic、前面
	// 合法行被就地回填链字段留下部分副作用。
	for i, r := range rows {
		if r == nil {
			return fmt.Errorf("auditseal: rows[%d] 为 nil", i)
		}
	}
	chain, lockName, err := spec.validate()
	if err != nil {
		return err
	}

	// sealInTx 是事务内的「读链尾 → 计算 → 插入」。锁必须由调用方在**事务外层**
	// 持有：GORM 的 Transaction 回调 defer 在 Commit 之前执行——若把
	// RELEASE_LOCK 放进回调，事务未提交就释放锁，第二个副本会读到旧链尾 ⇒
	// 链分叉（gormx#484）。
	sealInTx := func(tx *gorm.DB) error {
		var tailSeq int64
		tailHash := auditchain.GenesisHash
		row := tx.Raw(fmt.Sprintf("SELECT chain_seq, chain_hash FROM %s WHERE chain_seq > 0 ORDER BY chain_seq DESC LIMIT 1", spec.Table)).Row()
		var s int64
		var h string
		// 空表 / 无已密封行时 Scan 返回 sql.ErrNoRows：那是「链头为空」，走创世锚，
		// 不是故障。其余错误才上抛。
		if err := row.Scan(&s, &h); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("auditseal: 读链尾失败: %w", err)
		}
		if h != "" {
			tailSeq, tailHash = s, h
		}

		for _, r := range rows {
			tailSeq++
			spec.Set(r, tailSeq, tailHash, "")
			hash := chain.HashRow(r)
			spec.Set(r, tailSeq, tailHash, hash)
			tailHash = hash
		}

		return tx.CreateInBatches(rows, 100).Error
	}

	if db.Dialector == nil || db.Name() != "mysql" {
		return db.WithContext(ctx).Transaction(sealInTx)
	}

	// MySQL：GET_LOCK 是连接级会话锁。用 Connection 把连接钉住，锁在**外层**
	// 拿/放，内层 Transaction 在该连接上做完整提交/回滚——锁作用域覆盖 Commit。
	return db.WithContext(ctx).Connection(func(conn *gorm.DB) error {
		var got int
		if err := conn.WithContext(ctx).Raw("SELECT GET_LOCK(?, 10)", lockName).Scan(&got).Error; err != nil {
			return fmt.Errorf("auditseal: 获取链锁失败: %w", err)
		}
		if got != 1 {
			return fmt.Errorf("auditseal: 链锁 10s 内未获取（并发写入过密）")
		}
		defer func() {
			// 此时 Transaction 已结束（Commit/Rollback 完成）；收尾用 Background，
			// 调用方 ctx 已取消也要尽力解锁。失败不影响主结论但必须留痕
			// （会话锁可能泄漏到持锁连接关闭，池 lifetime 兜底）。
			if uerr := conn.WithContext(context.Background()).Exec("SELECT RELEASE_LOCK(?)", lockName).Error; uerr != nil {
				auditLog.Warn("auditseal: 释放链锁失败（事务结论不受影响；会话锁可能泄漏到持锁连接关闭）",
					"lock", lockName, logx.ErrKey, uerr)
			}
		}()
		return conn.WithContext(ctx).Transaction(sealInTx)
	})
}

// Verify 走查整条链。batch<=0 时一次载入（审计量级下足够）。
func Verify[T any](ctx context.Context, db *gorm.DB, spec Spec[T], batch int) (auditchain.VerifyResult, error) {
	var res auditchain.VerifyResult
	chain, _, err := spec.validate()
	if err != nil {
		return res, err
	}
	if db == nil {
		return res, errors.New("auditseal: db 为 nil")
	}
	if batch <= 0 {
		batch = 500
	}

	// 分页不能用 chain_seq > last 的 keyset：重复 chain_seq（并发分叉/篡改/
	// 数据损坏）跨页时会被静默跳过（gormx#488）。改为按 chain_seq 排序的
	// offset 分页（并列用 chain_prev/chain_hash 决胜，顺序稳定），并对读取到
	// 的已密封行校验 chain_seq 严格递增（重复/乱序直接判断点）。
	var recs []auditchain.Record
	var prevSeq int64 = -1
	offset := 0
	for {
		var page []*T
		if err := db.WithContext(ctx).
			Where("chain_seq > 0").
			Order("chain_seq ASC, chain_prev ASC, chain_hash ASC").
			Limit(batch).Offset(offset).Find(&page).Error; err != nil {
			return res, err
		}
		if len(page) == 0 {
			break
		}
		offset += len(page)
		for _, r := range page {
			seq := spec.Seq(r)
			if prevSeq >= 0 && seq <= prevSeq {
				res.OK = false
				res.Checked = int64(len(recs))
				res.FirstBrokenID = strconv.FormatInt(seq, 10)
				res.Reason = fmt.Sprintf("chain_seq 非严格递增（上一条 %d，当前 %d）——重复/乱序", prevSeq, seq)
				return res, nil
			}
			prevSeq = seq
			recs = append(recs, auditchain.Record{
				ID:        strconv.FormatInt(seq, 10),
				Canonical: chain.Canonicalize(r),
				PrevHash:  spec.PrevHash(r),
				Hash:      spec.Hash(r),
			})
		}
		if len(page) < batch {
			break
		}
	}
	if len(recs) == 0 {
		return auditchain.Verify(auditchain.SliceSource(nil))
	}
	opts := []auditchain.VerifyOption{}
	if head := strings.TrimSpace(recs[0].PrevHash); head != "" && head != auditchain.GenesisHash {
		// 前面存在未密封的历史行：以首行 prev 为锚，既不误报也不假装覆盖历史。
		opts = append(opts, auditchain.WithAnchor(head))
	}
	return auditchain.Verify(auditchain.SliceSource(recs), opts...)
}

// TsKey 时间入 canonical 的**唯一**格式化口。
//
// 精度取毫秒而不是 auditchain.NormalizeTs 的微秒：gorm 的 MySQL 方言把 time.Time
// 建成 datetime(3)（毫秒），微秒入哈希则读回必然被截断 ⇒ 重算哈希对不上 ⇒
// 校验假断（2026-12-09 由复核发现，属真实缺陷）。毫秒在 datetime(3)/(6) 与 SQLite
// 上都稳定回读，故以毫秒为 canonical 精度：精度高于存储精度才是错的方向。
//
// 固定 3 位小数 + UTC，避免零值省略（RFC3339Nano 会去掉末尾零，造成同一时刻
// 两种串写法）。
func TsKey(t time.Time) string {
	return t.UTC().Truncate(time.Millisecond).Format("2006-01-02T15:04:05.000Z07:00")
}
