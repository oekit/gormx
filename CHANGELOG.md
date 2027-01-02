

## [v0.24.3] — 2027-01-02

- fix(advisory-lock)：MySQL/MariaDB 方言 GET_LOCK/RELEASE_LOCK 参数改为 CAST(? AS CHAR)，修复 MariaDB 11.4 报 Error 4079 Illegal parameter data type bigint；阻塞式 RunWithAdvisoryLock 与非阻塞 TryRunWithAdvisoryLock 两处都改（#501）

关联问题单：gormx#501。

## [v0.24.2] — 2027-01-02

- advisory-lock：新增非阻塞 TryRunWithAdvisoryLock（try-lock 语义：锁占用即时返回 false，不阻塞等待）
- fix(auditseal)：Verify rows 含 nil 元素改为 fail-fast 错误，不再 panic（#492）
- build: 矩阵依赖地板对齐（pkg v0.95.0 → v0.95.1）
## [v0.24.1] — 2027-01-01

- fix(auditseal)：Verify 分页改 offset + 已密封行 chain_seq 严格递增校验——重复 chain_seq 时 keyset 游标（WHERE chain_seq > last）跨页跳过同序号剩余行，篡改尾行可假绿（3 行表 seq 1,2,2 实测返回 OK:true）（#488）
- auditseal 新增 verify_pagination_test.go：重复 seq + 篡改尾行 batch=2 必须判红、正常链 batch=1 三行全通过（#489）

关联问题单：gormx#488。

## [v0.24.0] — 2027-01-01

- auditseal：新增防篡改审计哈希链封装（Seal/Verify，MySQL GET_LOCK 串行化且锁覆盖完整事务 COMMIT 后才释放）；RELEASE_LOCK 失败改 logx.Warn 留痕（#480 #481 #484）

关联问题单：gormx#484。

## [v0.23.3] — 2026-12-30

- scoper 嵌套点号 Preload 逐层前缀注入可见性谓词（#473）

关联问题单：gormx#473。

## [v0.23.2] — 2026-12-30

- scoper Preload 套用可见性谓词；tenant Raw+Scan/Row 放行已声明租户；WithDeleted 查询面可见软删行（#466 #467 #468）

关联问题单：gormx#466、gormx#467、gormx#468。

## [v0.23.1] — 2026-12-29

- tenant/scoper：关联 JOIN 注入租户/可见性谓词，scoper 谓词带主表限定并 fail-closed 处理关联表无同名列（#462 #463）

关联问题单：gormx#462、gormx#463。

## [v0.23.0] — 2026-12-28

- tenant：Save/OnConflict upsert 注入租户谓词（MySQL fail-closed ErrUpsertUnsupported）（#448）；子查询构建链 tenant.Subquery 强制租户上下文（#451）；注入谓词带表限定修 JOIN ambiguous column（#452）；scoper：Rule.Scope 谓词置首并括组用户条件防 Or 化（#449）；gormrepo：WithQueryDecorator 的 scope 覆盖 Preload 关联查询（#450）

关联问题单：gormx#448、gormx#449、gormx#450、gormx#451、gormx#452。

## [v0.22.6] — 2026-12-28

- fix: SplitStatements 剥离块注释补空白防词元粘连；JSONSlice/JSONMap.Scan 空文本显式报错（#440 #442）

关联问题单：gormx#440、gormx#442。

## [v0.22.5] — 2026-12-28

- docs: 修正 sqlitedrv 迁移说明与 gormrepo 多租户示例占位说明（#432）

关联问题单：gormx#432。

## [v0.22.4] — 2026-12-27

- SQL 日志脱敏赋值分支按括号配对整体掩码函数调用值（gorm.Expr 第二参数不再明文落日志）（#431）

关联问题单：gormx#431。

## [v0.22.3] — 2026-12-27

- gormrepo/tenant: 堵 Or 条件跨租户旁路——用户条件合并为单个括号组、注册谓词整体 AND 安全谓词（#426）
- singleton: 构造器缺 db 参数 fail-loud，不再静默延迟报错（#427）

关联问题单：gormx#426、gormx#427。

## [v0.22.2] — 2026-12-26

- 修复 tenant.Row() 在无租户 ctx（fail-closed）时返回 nil *sql.Row 导致调用方 .Scan 解引用 panic：Row 链失败路径返回非 nil *sql.Row 且错误可诊断（ErrNoTenant 仍在 db.Error）（#421）

关联问题单：gormx#421。

## [v0.22.1] — 2026-12-26

- 修复租户隔离与写入回归：Row()/Rows() 补挂租户回调、批量 slice/map Create 不再 reflect panic、registered 弱引用不再持有已关闭 *gorm.DB；修复 gormrepo 在 MySQL 下 WhereGroup/OrGroup 的 ILIKE 改写与 GROUP BY 分页注入非法 ORDER BY；datatypes Value() 改返回 string 对齐 PG JSONB，migrate.SplitStatements 增加方言感知并对未闭合引号 fail-closed（#411 #412 #413 #414 #415 #416 #417）

关联问题单：gormx#411、gormx#412、gormx#413、gormx#414、gormx#415、gormx#416、gormx#417。

## [v0.22.0] — 2026-12-23

- BREAKING(tenant): Schema nil 或显式 Table 与模型 schema 不一致时除非 WithoutScope 返回 ErrNoTenant（堵跨租户 fail-open）；注册失败回滚清理
fix(gormrepo): GroupBy 计数子查询 Select("1")、外层不再重复套 queryDecorator；BREAKING Count/PaginateList 的 GroupBy total 统一为分组数
fix: RepairSequences 枚举 identity 序列（deptype='i'）并全程 schema 限定
BREAKING(migrate): 唯一键冲突仅显式幂等 INSERT 可跳过，普通 INSERT/UPDATE/DELETE 冲突失败；IsIgnorableError 收敛为 DDL 重复对象

## [v0.21.1] — 2026-12-22

- fix: 代码模式门禁收口——internal/openconfig 裸 Option 改名 ConfigOption；tenant 回调 AddError 返回值显式判空（消除两处新增 R2/R4a 违例）

## [v0.21.0] — 2026-12-22

- BREAKING: NewDefaultLogger/Open 默认日志级别 Info→Warn（缺省不再打印含完整绑定值的全量 SQL；需要 Info 显式 LogMode(logger.Info) 并建议 WithRedactColumns）
fix(cluster): OpenMySQLCluster 对 Replicas[i] 的 MaxOpenConns/MaxIdleConns/ConnMaxLifeMin 构造期 fail-fast（此前被 dbresolver 静默忽略）
refactor: OpenOption 解析单次化（internal/openconfig 单源，修复 HasSkipProbe/驱动入口二次应用选项副作用）

## [v0.20.0] — 2026-12-22

- BREAKING(crud): 删除旧非事务钩子 SetBeforeUpdate/SetAfterUpdate/SetBeforeDelete/SetAfterDelete 与 WithNotFoundErr（仅保留事务感知 Tx 钩子与 WithErrMapper 唯一错误映射入口）
BREAKING(tenant): 缺失租户上下文由隐式回落 Default 改为 fail-closed——FromContext 改返回 (string, bool)、新增 Lookup 与 ErrNoTenant，Query/Update/Delete/Create 回调无租户时报错（显式 Default 桶经 NewContext）

## [v0.19.0] — 2026-12-20

- feat: 新增 MySQL/PostgreSQL 主从入口（OpenMySQLCluster / OpenMySQLClusterDSN / postgresdrv.OpenCluster）——逐节点校验与探活聚合、dbresolver 读写分拆（#383）

关联问题单：gormx#383。

## [v0.18.0] — 2026-12-19

- feat: postgresdrv 子包 + OpenMySQLDSN DSN 直传（#374 #375）——新增 postgresdrv 驱动隔离子包（构造期 DSN 校验 fail-fast、池默认/日志透传、WithSkipProbe 跳过构造期 Ping）与根包 HasSkipProbe 预扫助手；新增 OpenMySQLDSN（ParseDSN 校验 + FormatDSN 规范化，拒绝空 DSN/空 host/非法 port）

关联问题单：gormx#374、gormx#375。

## [v0.17.1] — 2026-12-10

- feat(api-lifecycle): 接入 API 生命周期清单与门禁（--check-compat-doc）（#353）; docs: v0.17.0 特性契约入 README（#352）; ci(security): 启用 CodeQL 定时扫描（oekit/oekit#388）

## [v0.17.0] — 2026-12-08

- feat(crud): Delete 支持 TxRepository 事务对称回滚（#343）; feat(crud): 新增 SetBeforeUpdateTx/SetAfterUpdateTx/SetBeforeDeleteTx/SetAfterDeleteTx 事务感知钩子并收敛旧钩子契约（#344）; fix(gormrepo): BatchCreate 显式包裹事务消除 SkipDefaultTransaction 下部分提交（#345）; feat(intsoftdelete): 补充唯一键共存警示与 UniqueAliveIndexSQL DDL 辅助（#346）

## [v0.16.2] — 2026-12-05

- fix(dialect): MySQL DateBucket 统一返回 YYYY-MM-DD 文本（DATE_FORMAT 与 PG to_char/sqlite date 同形；parseTime=true 下不再返回 RFC3339；godoc 补三方言文本与时区语义）。fix(sequences): RepairSequences 对并发 DDL 尽力而为——读 last_value/读表 MAX/setval 遇序列或表已消失（SQLSTATE 42P01 / sql.ErrNoRows）跳过不整批失败，权限/连接等仍 fail-loud；真实 PG 竞态注入测试。

## [v0.16.1] — 2026-11-30

- - refactor: advisory_lock/migrate 两处 nil-ctx 内联改 contextx.OrBackground（2026-11-30 深挖审计残量收敛，gormx#311 载体）；logx 地板 v0.14.0。

## [v0.16.0] — 2026-11-29

- refactor(migrate)!: 删除无 ctx 兼容入口 Run(d, opts)（#303）——0 生产调用方（5 处测试已迁 RunContext）。BREAKING 迁移：Run(d, ...) → RunContext(ctx, d, ...)。

关联问题单：gormx#303。

## [v0.15.3] — 2026-11-24

- docs: CHANGELOG 补齐 v0.15.1/v0.15.2 版本节（tag 快照不可变，本版补上）——并带出新的地板：v0.15.3。

## [v0.15.2] — 2026-11-24

- docs: CHANGELOG 补齐 v0.15.1 版本节（tag 快照不可变，本版补上）——并带出新的地板：v0.15.2。

## [v0.15.1] — 2026-11-24

- docs: CHANGELOG 补齐 v0.15.0 版本节（tag 快照不可变，本版补上）——并带出新的地板：v0.15.1。

## [v0.15.0] — 2026-11-24

- feat(tenant): 多租户强制谓词注入子包（#225，与 scoper 互补）——scoper 是调用侧逐查询显式 Scopes 的行级可见面；本包是**存储层强制注入**面：经 Register 挂上 GORM 回调后，谓词 tenant_id = tenant.FromContext(ctx) 进每个 Query/Update/Delete——新查询漏挂从「安全事故」变「不可能」。表带 tenant_id 列 ⇒ 谓词无条件注入；无该列的全局基础设施表不受影响（零声明接入）。无租户声明（ctx 未写入）⇒ Default 桶，fail-closed 方向是「无声明 = 默认租户」而非「无声明 = 全可见」。逃生门 WithoutScope（跨租户对账/清理，调用方注释写明理由）；软删除谓词同事注入（表带 deleted_at 列且 ctx 未 WithDeleted ⇒ deleted_at IS NULL），逃生门 WithDeleted 供清理/恢复/取证面；Create 回填 tenant_id 零值时从 ctx 归一值回填，显式写入优先；注册 fail-loud（回调重名/失败即返回 error——回调缺失 = 租户隔离静默失效，必须拒绝半注册状态启动）。
- feat: PG 自增序列对齐 RepairSequences（#226）——PG 方言下按表模型的自增列做序列对齐；非 PG 方言返回 ErrSequenceRepairUnsupported（序列对齐仅支持 postgres 方言）。
- build: 依赖地板对齐（矩阵地板波次）——新地板：github.com/oekit/pkg v0.60.0 。零行为变化；已发布产物的 go.mod 地板此前滞后于矩阵登记版本，本版把新地板焊进已发布产物。

## [v0.14.2] — 2026-11-23

- build: 依赖地板对齐（矩阵地板波次）——新地板：github.com/oekit/pkg v0.60.0 。零行为变化；已发布产物的 go.mod 地板此前滞后于矩阵登记版本，本版把新地板焊进已发布产物。

## [v0.14.1] — 2026-11-21

- 第三轮设计/缺陷审计（2026-11-21）gormx 修复：

- fix: Open 先应用全部 gorm.Option 再仅补零值默认——WithLogger(WithRedactColumns)+WithGormOptions 组合不再静默清掉脱敏 Logger（SQL 日志 password 外泄修复）；SkipDefaultTransaction 等不再被连带覆盖（#268）
- fix: 审计插件注入前 maps.Clone 副本——并发复用 fields map 不再 fatal concurrent map writes（#268）
- fix: Selects 白名单受限时插件显式追加审计列——SetUpdateColumns 下 updated_by 不再被静默剔除（#268）
- fix: gormrepo List 分页无排序时注入主键 tiebreaker（对齐 #95 Paginate 口径）——跨页行重复/丢失修复（#269）
- fix: IsUniqueViolation 增加 *mysql.MySQLError 1062 类型化分支（文案匹配留兜底）——非英文 lc_messages 下唯一冲突不再报 500（#269）

关联问题单：gormx#268、gormx#269。

## [v0.14.0] — 2026-11-20

- fix(mysql): OpenMySQL 补 redisx#217/#149 同族护栏——Host 空/Port 越界拨号前 fail-fast（修复漏配 db.host 静默连本机）、IPv6 经 net.JoinHostPort 括号化、DSN 改经驱动 FormatDSN 规范出口、构造期 Ping 探活失败回收聚合（新增 WithSkipProbe 供测试/离线跳过）（#262）
⚠ 行为面：漏配 Host/Port 越界此前静默拼坏 DSN（Host 空实际连本机），升级后启动即报错

## [v0.13.2] — 2026-11-20

- - fix: OpenMySQL 构造期护栏——Host/Port 校验 + JoinHostPort 括号化 + FormatDSN + 探活失败回收聚合（新增导出 WithSkipProbe 跳过连通性验证选项，当前仅 OpenMySQL 消费）（#262）

关联问题单：gormx#262。

## [v0.13.1] — 2026-11-18

- 分页信封口径收敛 pkg/pagination.ComputePages/ServedPage 单源——Paginate 与 crud.Service.List 删除本地 ceil/溢出判据两份(#248,#233/#246 回归钉零改动)

关联问题单：gormx#248。

## [v0.13.0] — 2026-11-18

- crud.Service.List 分页信封补溢出回退,与 #233 Paginate 口径对齐——超大页码信封不再自称与实际服务页不一致(#246);主键列解析五处复制收敛 PrimaryKeyField/PrimaryKeyColumn 单源(#247)

关联问题单：gormx#246、gormx#247。

## [v0.12.2] — 2026-11-16

- refactor: fmt.Errorf → oekit/pkg/errors 三形态对位替换（#520 替换波）+ 依赖地板抬至 pkg v0.52.0。文案逐字节同形（测试断言零修改），多 %w/%w 居中/哨兵前置形态按仓规保留

## [v0.12.1] — 2026-11-14

- fix: 审计批报 7 单——池配置逐项 set(#229)/SplitStatements 未闭合块注释 fail-closed(#230,**BREAKING:签名 +error**)/IntSoftDelete.Scan fail-closed(#231)/advisory lock 取消路径尽力解锁(#232)/分页溢出回显一致(#233)/ILIKE 方言分派 MySQL 改写 LOWER(#234)/AuditPlugin 全整数家族(#235)

## [v0.12.0] — 2026-11-13

- **BREAKING**：删除 sqlitedrv.OpenPureGoSQLite 迁移别名（#72 迁移期旧名接替者退役）。下游迁移：sqlitedrv.OpenPureGoSQLite(dsn) → sqlitedrv.Open(dsn)（签名不变，纯改名）。地板随迁 pkg v0.48.0 / logx v0.11.0。

## [v0.11.15] — 2026-11-13

- 9 单修复批：GetByIDForUpdate 主键 QuoteTo 参数化（#194）、scoper fail-closed（#195）、Omit 白名单收口（#196）等；地板对齐 pkg v0.47.0。

## [v0.11.14] — 2026-11-12

- - refactor(singleton): Save/GetOrCreate 收敛 runWithUniqueRetry 单源（#172）——「FOR UPDATE 锁行读 + IsUniqueViolation 唯一冲突重试一次」的 for-attempt 骨架只此一份，两方法只留事务内策略闭包；#99/#112 类判据修补此后改一处生效
- refactor(crud): BaseService 事务/非事务两条 Update 路径收敛 applyUpdate 五步管线（#173）——读行 → beforeUpdate → updateEntity 转换 → repo.Update（含 no-op 口径）→ afterUpdate 只此一份，分支只剩 load/persist 两个闭包；错误出口统一 updateOutErr（not-found → notFoundError，其余 → outErr）
- refactor: 标识符白名单正则单源 internal/sqlident（#174）——根包 SubqueryIn column 与 crud Where/Or field 共用一份（crud 是 ORM 无关包、根包不依赖它，双向都不宜 import 对方）；错误文案改引 PlainPattern 常量，排序/投影复合白名单拼接 PlainBody 同源
- refactor: 「引号/括号感知的顶层分隔符切分」单源 internal/sqltext（#175）——redact 与 migrate 同用一份带逃逸的正典版；逃逸口径裁定以 redact 版（#138）为准：双写引号与反斜杠转义均识别，migrate 旧版裸引号状态机无逃逸处理；migrate.splitTopLevelClauses 换源后顺带获得反斜杠逃逸能力，对含转义引号的 DDL（DEFAULT 'it\\'s,x' 等）是修正而非回归
- refactor(logger): Trace 三分支重复的 traceSQL + rowsStr 格式化块收口 emitSQL（#176）——公共字段（caller/elapsed_ms/rows/sql，SQL 过 redactor）统一拼装，三分支只留判级与差异字段（err/threshold）
- fix(migrate): 新增 RunContext(ctx, d, opts)，ctx 贯穿全链路（#177）——每条语句 d.WithContext(ctx).Exec（DDL 可取消/超时中断）、LockKey 路径 ctx 进 RunWithAdvisoryLock（MySQL GET_LOCK(?, -1) 无限阻塞拿锁可被 ctx 取消中断）；Run 保留为 RunContext(context.Background()) 薄包装，旧签名兼容不 BREAKING
- fix(redact): redactor 正则编译失败不再静默降级为「不脱敏」（#178）——打 ERROR 告警（列名清单 + err）并 fail-closed：redact 整句替换 ***，与「空集返回 nil = 未配置」严格区分（旧 fail-open 使 #106 要防的泄漏面静默重开）
- chore: 抬地板 go 1.26.0 + logx v0.10.0 + pkg v0.45.0（依赖仓本战役已发新 tag，先小 PR 抬地板合入再 train）；ci.yml go-version '1.26'

关联问题单：gormx#172、gormx#173、gormx#174、gormx#175、gormx#176、gormx#177、gormx#178。

## [v0.11.13] — 2026-11-11

- fix(migrate): execSplitAlters 的非 ADD 守卫补查 head（#164）——首个 ADD 之前的非 ADD 子句（DROP/CHANGE/MODIFY）此前漏检，并被携带进每条拆分语句：head 的 ignorable 失败把要加的列整条连坐吞掉（execSplitAlters 却报「多列 ALTER 已拆分执行」，迁移绿、schema 永久缺列）。现按单里修法「head 的可 ignorable 子句单独先执行/剥离」：head 子句逐条单独先执行（失败 ignorable 跳过、否则上抛），ADD 条目只带 `ALTER TABLE <表>` 前缀裸拆；tail 混入非 ADD 子句仍按契约不做拆分，且收紧为守卫命中即零执行

关联问题单：oekit/gormx#164。

- fix(transaction): IsUniqueViolation 真窄判据（#163）——pg 错误码改类型化字段判定（errors.As 命中 SQLState() 投影后比对 SQLSTATE == 23505，口径同 migrate 的 pgconn 投影），删除裸子串 "23505" 匹配（错误文本里的列号/端口/字节数命中即把语法/网络错误误判成唯一冲突，「窄判据」注释与实现相反）；文案兜底只留三条确切措辞与 pgconn.Error() 的码邻接形态 "(SQLSTATE 23505)"，补负例钉住误命中面

关联问题单：oekit/gormx#163。

- fix(pagination): Paginate 计数语句剔除 LIMIT/OFFSET（#161）——baseDB 自带分页（gormrepo.ApplyQuery 的 withPaging 形态）时计数变成 `SELECT count(*) FROM users LIMIT 10 OFFSET 10`，聚合单行被 OFFSET 跳过 ⇒ page≥2 时 Total 恒为 0（Items 却有数据、Pages=0 让剩余页永远取不到）。gormrepo.PaginateList 同步只由 req 施加分页（q 的 Page 不再带进语句），两条公开分页 API 的 total 口径归一

关联问题单：oekit/gormx#161。

- fix(crud): WithNotFoundErr 只替换 not-found（#160）——旧实现无条件替换全部错误，唯一键冲突（duplicate/409 语义）被伪装成 not-found 404，gormx.IsUniqueViolation 判据随之恒 false；现仅 errors.Is(err, ErrNotFound) 命中才替换，duplicate 等其余错误原样上抛

关联问题单：oekit/gormx#160。

- 现代语言特性（贴合处落地）：errors.Is/errors.As（#163 类型化判据、#160 条件映射）、strings.EqualFold/strings.IndexAny（migrate 的 ALTER 前缀与子句切分）、for range int（子句扫描、测试造数）、max（括号深度下溢保护）

## [v0.11.12] — 2026-11-11

- fix(crud): Order/GroupBy/Select/Preload 标识符白名单 fail-closed（#154）——白名单外的排序/分组/投影/关联名整条丢弃并按 #135 口径经 Err() 累计、Strict() 当场 panic，前端可控字段名不再原样内插 SQL；合法调用（字段 [ASC|DESC]、点分关联路径、裸标识符 / * / t.* 投影）原样透传向后兼容

关联问题单：oekit/gormx#154。

- fix(crud): Page 入口归一，响应信封与实际 LIMIT/OFFSET 口径一致（#155）——Page(0, 0)（或负值）此前 SQL 打 LIMIT 20、信封却按「未分页」0/0 上报，调用方拿 20 条以为拿到全量；页长超 500 时信封报原值而 SQL 已被钳到 500，同样是谎报。入口 Normalize 后 GetPage/Spec.Page 回写生效值，未调用 Page() 的「未分页」0/0 语义不变

关联问题单：oekit/gormx#155。

- chore: #138（SQL-log redactor 引号逃逸泄漏）核实已由 v0.11.10（05962bc）修复并已验证回归转绿，本版无 #138 代码变更。

## [v0.11.11] — 2026-11-10

- - build: 依赖地板对齐（floor sync，无代码变更）

## [v0.11.10] — 2026-11-10

- - fix(redact): skipQuoted 统一引号区段跳过——含引号/逃逸的 INSERT 元组不再静默 no-op 泄漏原文；不可解析整段 *** 失败闭合（#138）

关联问题单：gormx#138。

## [v0.11.9] — 2026-11-10

- - build: 依赖地板对齐（floor sync，无代码变更）

## [v0.11.8] — 2026-11-10

- - fix(pagination): Paginate 计数语句丢弃 Selects——total 与实际返回条数一致，页数不再整体偏一（#136）
- - feat(crud): Query.Err() 累计 fail-closed 渲染错误 + Query.Strict() 渲染 1=0 当场 panic——恒假条件对调用方可见（#135）

关联问题单：gormx#135、gormx#136。

## [v0.11.7] — 2026-11-08

- fix(subquery): SubqueryIn/DeleteBySubquery 的 column 参数过标识符白名单 fail-closed（#122，与 crud Where/Or 的 #100 同款纪律）——mysql 派生表路径经 Select(string) 原样渲染，白名单外的值（逗号多列/括号表达式/子查询）此前会被原样拼进 `SELECT <column> FROM (...) AS gormx_dt` 的裸拼面；白名单 `^[A-Za-z_][A-Za-z0-9_.]*$`（含表限定名），拒绝时经 AddError 报错且 SQL 零泄漏
- test(migrate): 测试库 DSN 加 uuid 轮次唯一后缀（#117，同根包 newTestDB 先例）——此前 DSN 只按 t.Name() 命名 + cache=shared：共享缓存内存库进程存活期内同 DSN 指向同一个库、t.Name() 在 -count=N 下每轮相同 ⇒ 第二轮撞第一轮残留数据（UNIQUE constraint failed，3 用例恒红）；本版起 migrate 包 -count=2 全绿

关联问题单：gormx#117、gormx#122。

## [v0.11.6] — 2026-11-08

- build: 依赖地板对齐——本版把 oekit 依赖地板抬到各依赖当前最新已发布版本（matrix-tools/scripts/align_floors.py 维护轮）

## [v0.11.5] — 2026-11-08

- feat: 模糊查询参数原语 EscapeLike/LikeContains/LikePrefix/LikeSuffix（#114）——LIKE 通配符转义与四种匹配形态，消费方不再手写转义

关联问题单：gormx#114。

## [v0.11.4] — 2026-11-08

- docs(singleton): #112 收口——该单为 #99 的重报（Save/GetOrCreate 收敛只认 gorm.ErrDuplicatedKey，sqlite/未开 TranslateError 下唯一冲突是裸文案、收敛从不触发），修复已随 v0.11.3（PR #107）落地（判据改 IsUniqueViolation——其内含 errors.Is(gorm.ErrDuplicatedKey) 分支，语义覆盖 #112 建议的 \|\| 组合式；含 sqlite 裸文案冲突的确定性收敛回归测试）；本版把 singleton.go 与回归测试的注释标注对齐重报单号，无行为变更

关联问题单：gormx#99、gormx#112。

## [v0.11.3] — 2026-11-07

- feat(datatypes): 新子包——JSONSlice[T]/JSONMap[K,V] 泛型 JSON 列类型，Scan/Value 五件套收编，nil↔NULL 与空集合可区分（#80）
- feat(subquery): SubqueryIn/DeleteBySubquery 方言安全子查询 DML 构造器——MySQL 1093 自动派生表包装，含批量 CAS 认领 recipe（#81）
- fix(pagination): Paginate 无 ORDER BY 时按主键注入 tiebreaker——OFFSET/LIMIT 无序未定义关闭（#95）
- fix(migrate): IsIgnorableError 类型化判定——MySQL 错误号/PG SQLSTATE 优先，纯文案匹配降为兜底（#96）
- fix(gorm): 连接池 WARN 区分「未传 option」与「显式传 0」——显式配置零值不再被误导成漏配（#97）
- feat(migrate): Options.LockKey——非空时全量执行包进 RunWithAdvisoryLock，多副本 DDL 串行化一等公民（#98）
- fix(singleton): SingletonRepo 收敛判据改 IsUniqueViolation——sqlite/未开 TranslateError 下收敛不再失效（#99）
- fix(crud): Where/Or 字段名标识符白名单校验——白名单外 fail-closed（#100）
- fix(pagination): Paginate 不再原地 Normalize 调用方共享 PageRequest——只读副本计算（#101）
- feat(scoper): 新子包——Rule[T] 单源驱动 SQL WHERE 面与内存 Allows 面，行级 scope 双轨关闭（#102）
- feat(pagination): gormx.Page 参数类型——NormalizePage+Offset/Limit/Scope/Request 一体（#103）
- docs(migrate): SplitStatements DELIMITER 局限声明 + 命中 DELIMITER 打根因 WARN（#104）
- feat(patch): SavePatch[M] 指针字段补丁部分更新——nil 不触碰、显式零值可写，Save 清零/手搓 updates map 两难消灭（#105）
- feat(logger): WithRedactColumns 列级脱敏 + Open godoc「Info=含值」警示——敏感列不再随 SQL 日志外泄（#106）

关联问题单：gormx#80、gormx#81、gormx#95、gormx#96、gormx#97、gormx#98、gormx#99、gormx#100、gormx#101、gormx#102、gormx#103、gormx#104、gormx#105、gormx#106。

## [v0.11.2] — 2026-11-06

- build: 矩阵依赖地板对齐（维护轮 #233）

## [v0.11.1] — 2026-11-06

- fix(migrate): 脚本路径改 path.Join——embed.FS 的 fs.ValidPath 拒绝 "./mysql/x" 形态，Root=""/"." 的消费方此前会全量误报缺文件（消费方 kuboard-go/pkg/ddl 实录）

## [v0.11.0] — 2026-11-06

- feat: 新增 IntSoftDelete 整型软删除原语（deleted TINYINT 0=未删 1=已删）——查询/更新自动带 deleted=0，DELETE 自动改写 UPDATE；按主键删除自建 WHERE IN（与 gorm.SoftDeleteDeleteClause 语义一致）。feat: 新增 migrate 子包——「裸 SQL 脚本 + 单层平铺清单」建表/升级执行器：按 Target 选目录全量执行、SplitStatements（注释剥离+引号内分号不切分）、IsIgnorableError 幂等白名单、多列 ALTER ADD 失败自动拆单列逐条执行。来源：kuboard-go 已验证实现上移（matrix 决策 U1/U3）

## [v0.10.1] — 2026-11-06

- build: 矩阵依赖地板对齐（维护轮 #233）

## [v0.10.0] — 2026-11-06

- feat: 新增 `RunWithAdvisoryLock(ctx, db, key, fn)` 会话级咨询锁原语（[#79](https://github.com/oekit/gormx/issues/79)）——多副本迁移串行化的标准形态：拿锁→执行→解锁**钉在同一条连接**上（gorm `Connection()`，底层 `*sql.Conn`）。坑在连接池语义：`db.Exec("SELECT pg_advisory_lock(?)")` 与 `defer db.Exec("SELECT pg_advisory_unlock(?)")` 各自从池取连接，解锁落在另一条连接时是**空操作（不报错）**——锁随持锁连接归还池而泄漏（会话级锁不随归还释放），第二个副本的阻塞式拿锁等到持锁连接关闭（池 lifetime 分钟级）= 并发首启挂死；且 database/sql 池的 LIFO 空闲复用让单线程下解锁大概率落同连接——缺陷单进程内近乎不可见、无报错，只在多副本/并发 churn 下显形。契约：fn 结束（含 panic）必然解锁（defer 落在持锁连接）；拿锁阻塞可被 ctx 取消中断（未拿到锁的路径不解锁）；解锁走 `context.Background()`（收尾路径调用方 ctx 已取消也必须尽力解锁），解锁失败打 ERROR（锁泄漏到持锁连接关闭，池 lifetime 兜底，告警面应覆盖）；方言 postgres=pg_advisory_lock/unlock、mysql=GET_LOCK/RELEASE_LOCK（同键同坑一并收编，int64 键型共用）、其余（含 sqlite）返回类型化 `ErrAdvisoryLockUnsupported`——互斥诉求在不支持方言上显式报错，不静默退化成无锁执行

关联问题单：gormx#79。

## [v0.9.0] — 2026-11-05

- **BREAKING** fix(pool): `WithConnectionPool` 参数顺序对齐 database/sql 习惯（[#76](https://github.com/oekit/gormx/issues/76)）——原签名 idle 在前，与 `SetMaxOpenConns`/`SetMaxIdleConns` 的声明次序相反；传反**不报错**，只会静默把 MaxOpenConns 设成 idle 值（idle > open 的组合 database/sql 不报错，行为是 idle 永远达不成——bianque 装配点实录：想要 open=50/idle=10 实际 open=10/idle=50，靠调用点逐参命名防复发是宿主自律不是库防线）。新签名 `(maxOpenConns, maxIdleConns int, connMaxLifetime time.Duration)`；仓内调用点随迁（`OpenMySQL` 按 MySQLConfig 字段名装配、语义不变），0.x 阶段 breaking 可接受，迁移行：交换前两个实参位置
- fix(pool): 连接池 opt-in 静默退化守卫（[#75](https://github.com/oekit/gormx/issues/75)）——不传 `WithConnectionPool` ⇒ `MaxOpenConns=0`（database/sql 缺省无上限），多副本部署下必然打满 PG max_connections（bianque 上线首日事故实录：排查「连接数为什么不受控」才发现库内有配置能力、只是没被激活——「配置能力藏在库深处=没人知道它是什么、也就没人能发现它没生效」）。`Open` 对「MaxOpenConns 未设上限」的形态（含只传 WithConnMaxIdleTime 的部分配置）打一条 WARN（不拦行为——单实例开发/批处理可能确有意为之），Open 的 doc 顶部声明「池配置是 opt-in，不传=无上限，生产必须显式配置」
- feat(sqlite): 新增 `IsBusyErr(err) bool` 类型化判定原语（[#77](https://github.com/oekit/gormx/issues/77)）——宿主（bianque 全仓 5 处）此前各自 `strings.Contains("database is locked")`：错误文本判定是系统性技术债，且**已经失效过一半**——modernc 系驱动的 busy 文案是 "The database file is locked (SQLITE_BUSY)"，不含经典 mattn 子串 "database is locked"，宿主的文本匹配在新驱动下本就拦不住 BUSY。判定面单源在本库：①类型化路径（主）——modernc.org/sqlite 的 `*sqlite.Error` 实现 `Code() int`，SQLITE_BUSY=5/SQLITE_LOCKED=6，以**局部接口**断言而非 import 驱动包（根包零 sqlite 驱动链接的 #72 门禁不被破坏），码命中后仍要求文案带 SQLITE_BUSY/SQLITE_LOCKED 标记（防其他库同名 `Code()` 误报）；②文本兜底——经典 mattn 文案（大小写不敏感）。沿 errors 链遍历（gorm/驱动包装层透明）。补**真 busy 集成用例**（两条连接写同一文件库、A 持 IMMEDIATE 锁 B 立撞 BUSY——闭合「宿主无法在单测里构造真 busy」的等价性验证缺口；注：memory+cache=shared 模式构造不出——glebarez 驱动对 SQLITE_LOCKED_SHAREDCACHE 走 unlock_notify 内部无限等待，锁等待被驱动吞掉）

关联问题单：gormx#75、gormx#76、gormx#77。

# Changelog — oekit/gormx

所有 notable 变更记录如下。格式参考 [Keep a Changelog](https://keepachangelog.com/)。

## [v0.8.0] — 2026-11-04

- fix(sqlite)!: 纯 Go sqlite 入口移出根包，新增 `gormx/sqlitedrv` 子包（#72）——
  根包 `gormx`、`crud/`、`gormrepo/` 生产代码**零 sqlite 驱动链接**
- ⚠️ breaking：`gormx.OpenPureGoSQLite`（根包入口）移除。迁移：改 import
  `github.com/oekit/gormx/sqlitedrv`，调用 `sqlitedrv.Open(dsn, opts...)`
  （迁移别名 `sqlitedrv.OpenPureGoSQLite` 同签名，可只改 import 路径）

**根因**：glebarez 系（`github.com/glebarez/go-sqlite`）与 `modernc.org/sqlite`
都在 `init()` 里 `sql.Register("sqlite", ...)` ⇒ 同一二进制链接两者启动即
`panic: sql: Register called twice for driver "sqlite"`。旧入口住根包 ⇒
只要用 gormx（哪怕只用 MySQL/CRUD/事务）就带上 glebarez 的注册副作用，
与任何直接使用 `modernc.org/sqlite` 的库（agent-memory 等）组合启动即炸
（消费方实证：code-review-service）。

**判据**（可执行契约，非文档承诺）：

- `deps_sqlite_link_test.go`：AST 静态断言核心包生产代码零 sqlite 驱动
  import（含正对照——sqlitedrv 确实接线 glebarez，防门禁空转）；
- `sqlite_conflict_repro_test.go`：炸点复现对——正对照「根包 + modernc
  干净启动」（修复前真红）、负对照「sqlitedrv + modernc 仍 panic」（边界
  如实固化：驱动注册副作用是上游行为，显式 import sqlitedrv 的二进制
  不得再直接 import modernc）；
- 两项判据均经变异自证：根包混入 glebarez ⇒ 门禁与复现正对照精确转红。

**边界**：`sqlitedrv` 与 `modernc.org/sqlite` 仍不可同二进制共存（详见
包文档）；mattn 系（`gorm.io/driver/sqlite`）注册 "sqlite3" 不受影响。

关联问题单：gormx#72。

## [v0.7.1] — 2026-11-03

- 修 FilterBuilder.Add OR 片段自动加括号，消灭 `(... AND a) OR b` 击穿组合条件（#63）
- 新增 WhereGroup/OrGroup 分组条件、FIND_IN_SET 白名单与 WhereRaw 逃生舱（#64）

关联问题单：gormx#63、gormx#64。

## [v0.7.0] — 2026-11-03

- feat(crud)!: Writer 写方法回传 RowsAffected + UpdateOption 列白名单（immutable 列保护）+ ErrMapper 错误出口可映射消费方码表（#60 #61 #62）
- ⚠️ breaking：crud.Writer 四个写方法签名加 (int64, error)；BaseService.Delete 缺失记录由静默成功改 404

关联问题单：gormx#60、gormx#61、gormx#62。

## [v0.6.6] — 2026-11-02

- build: 矩阵内依赖地板 `pkg` v0.31.0 → v0.31.1（维护轮全量对齐；本版不含 API 变更）

## [v0.6.5] — 2026-11-01

- feat(paginate): Paginate 自动 Model 推导（忘设 Model 不再报 Table not set）+ MapQueryError 统一 404/500 映射；queryFn 容忍 nil

## [v0.6.4] — 2026-10-28

- fix(deps): 主模块去掉 CGO 驱动 `gorm.io/driver/sqlite`，测试改用纯 Go 驱动
  `github.com/glebarez/sqlite` —— 该驱动此前**生产代码零使用**（只在测试里），
  却是主模块 go.mod 的直接依赖 ⇒ 后果：① 本模块自己的测试套件**跑不了免 CGO
  环境**（实测 `CGO_ENABLED=0 go test ./...` 全部失败："go-sqlite3 requires cgo to
  work. This is a stub"），而 NAS 套件 / 容器静态构建（`CGO_ENABLED=0`）正是消费方
  ⇒ **消费方能构建的环境，库自己却不可测**；② 判据 `IsUniqueViolation` 的 sqlite
  分支声称覆盖「glebarez 纯 Go 驱动」的文案，而测试只跑 CGO 驱动 ⇒ **验证面 ≠
  承诺面**（纯 Go 驱动的文案若变化，库内测不出来）。改用纯 Go 驱动后：测试套件可在
  `CGO_ENABLED=0` 下运行，sqlite 文案由**承诺的那个驱动**直接验证
  （实际文案 "constraint failed: UNIQUE constraint failed: <表>.<列> (2067)"），
  主模块不再依赖任何 CGO 驱动（见 oekit/gormx#36）
- feat(sqlite): 新增 `OpenPureGoSQLite(dsn, opts...)` —— 免 CGO 的 sqlite 打开入口
  （与 `OpenMySQL` 对称），消费方不必各自拼驱动、拼出与判据口径错配的组合

## [v0.6.3] — 2026-10-28

- fix(gormrepo): 计数语句不再被 `Selects` 污染——GORM 的 `Count` 在 `Statement.Selects` 非空时生成 `COUNT(<列>)` 而非 `count(*)` ⇒ 该列为 NULL 的行被漏计（实测 3 行含 1 行 `name IS NULL` ⇒ total 报 2），列名写错时直接 SQL 报错 `no such column` 令计数整体不可用；分组计数同样受害。修法：计数路径一律丢弃 `Selects`（计数语义是「行数」，与查哪些列无关），列表路径不变

## [v0.6.2] — 2026-10-27

- fix: `IsUniqueViolation` 补 sqlite 分支——glebarez/sqlite（纯 Go 驱动）撞唯一键的文案是
  `UNIQUE constraint failed: <表>.<列>`，既不映射 `gorm.ErrDuplicatedKey`（未开
  TranslateError），也不含 mysql/pg 的措辞 ⇒ 原实现**判不出来**。消费方实证：
  pigeonbox/core 默认库就是 sqlite，其手搓判据正是为补这一段（oekit/gormx#30）。
  同时补负例用例，确保 `CHECK constraint failed` / `FOREIGN KEY constraint failed`
  这类普通约束错误不被宽判据误判成唯一冲突。

## [v0.6.1] — 2026-10-19

- build: 矩阵内依赖地板对齐（align_floors 不动点）：logx v0.6.0 → v0.7.0、pkg v0.11.0 → v0.15.1

## [v0.6.0] — 2026-10-19

**BREAKING**: crud/gormrepo 主键类型泛型化（#7 问题 1）——接口全链路加 `ID comparable`
泛型参数，文本主键（TEXT PRIMARY KEY）/UUID 等项目可直接实现 crud 契约，不再被写死 int64。

- crud：`Reader[T]`/`Writer[T]`/`Repository[T]`/`TxRepository[T]`/`Service[T, C, U]` →
  `[T, ID comparable]`；`BaseService`/`NewBaseService`/Set*Hook 签名同步（`id int64` → `id ID`）。
  存量调用点机械迁移：`NewBaseService[T, C, U](repo)` → `NewBaseService[T, int64, C, U](repo)`
- gormrepo：`GormRepository[T]` → `[T, ID comparable]`；`WithQueryDecorator`/`WithScopeRequired`
  维持 `[T]`（decorator 不接触 ID，无需迁移）
- **行为加固（同波）**：GetByID/Delete/BatchDelete 主键条件从 GORM 内联值改为
  `clause.PrimaryColumn`（schema 解析 + 参数化）——GORM 将内联非数字 string 按 SQL 片段解析，
  内联形态对文本主键是注入面/语法错误；int64 路径 SQL 语义不变；GetByID 未命中错误格式
  `id=%d` → `id=%v`
- 根包 `model.go`（BaseModel 系列）与 `singleton.go`（Identifier）**保留 int64**：
  自增主键便捷基类，文本主键项目自定义实体 struct 即可
- 新增文本主键回归测试（string PK 全路径：GetByID/UpdateFields/Delete/BatchDelete/
  BaseService 事务路径/-race）
- 消费方波次：data v0.14.0（crud 壳别名参数化 + cached ID 泛型化，go 地板 1.25+）、
  hertz v0.7.0（crudh WithIDParser）

## [v0.5.5] — 2026-10-17

- fix(deps): logx 地板 v0.5.0 → v0.6.0（零代码改动）

## [v0.5.4] — 2026-10-17

- pkg 地板 v0.10.0 → v0.11.0（零代码改动）

## [v0.5.3] — 2026-10-17

- fix(deps): pkg 地板 v0.9.3 → v0.10.0（拆分版，零代码改动）

## [v0.5.2] — 2026-10-17

- fix(deps): 内部依赖地板全量对齐最新——pkg v0.1.3 → v0.9.3、logx v0.1.9 → v0.5.0；go 最低版本降至 1.24.0（gorm 生态无回抬，自然落点）

## [v0.5.1] — 2026-10-17

仓库结构重置后的首个版本（历史与旧版本号 v0.1.0–v0.3.0 已清空重做，从 v0.5.1 起算）。

### 目录结构

```
github.com/oekit/gormx                 # package gormx — 连接池增强/分页/事务（模块根）
├── crud/                              # package crud — 框架无关 CRUD Service
└── gormrepo/                          # package gormrepo — GORM 仓储实现
```

- **删除重复层** `crud/gormrepo/`（与根 `gormrepo/` 字节级重复的副本）
- 仓储实现的规范 import 路径统一为 `github.com/oekit/gormx/gormrepo`

### 能力面

- `gormx.Open` / `OpenMySQL` — 函数选项连接池（`WithConnectionPool` 等）
- `gormx.Paginate` — 单查询分页
- `gormx.InTransactionContext` — 事务上下文
- `gormx.FilterBuilder` — 过滤条件构建
- `gormx.Model` — 通用模型基座
- `crud.NewBaseService[T, CreateReq, UpdateReq]` — 框架无关 CRUD Service
- `crud.Repository` / `TxRepository` — 仓储接口；TxRepository 解锁
  Update 的「事务 + FOR UPDATE 行锁」防丢更新，afterUpdate 钩子失败整体回滚
- `gormrepo.NewGormRepository[T](db, opts...)` — GORM 仓储实现
- `gormrepo.WithQueryDecorator` / `WithScopeRequired` — 多租户行级隔离（#4）：
  scope 自动注入（含按 ID 的 Get/Update/Delete），fail-closed 可选
- 零 tracing 注入：SQL Span 经 `github.com/oekit/tracing/gormotel` 显式挂载

### 迁移（从旧路径 / 重复层）

| 旧 | 新 |
|---|---|
| `github.com/oekit/gormx/crud/gormrepo` | `github.com/oekit/gormx/gormrepo` |
| `github.com/oekit/gorm`（已更名历史） | `github.com/oekit/gormx` |
