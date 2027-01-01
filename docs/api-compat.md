# API 兼容策略与生命周期分级

> 口径单源见 oekit/matrix-tools/docs/api-lifecycle-guide.md
> （三档分级、breaking 定义、since 复算公式、嵌套模块边界与 symbols remove 纪律）；
> 本文件是其在本仓的实例化，字段语义以单源口径书为准。

> 写给两拨人：**消费方开发者**——升级 gormx 前想知道「哪个包敢随便升、哪个
> 要读 CHANGELOG」；**改本仓的 AI 代理与维护者**——改代码前先知道「这个级别
> 允许我改什么」。
>
> 本文件是 `api-lifecycle.yaml` 的**口径书**：分级的语义在这里定义，清单登记
> 事实，机器门禁保证两边不漂。

## 三档分级

| 级别 | 承诺什么 | 消费方该怎么用 |
|---|---|---|
| **Stable** | 同一 minor 线内只允许 additive（新增导出符号、新增方法且给零值默认实现、新增错误值）；跨 minor 需要破坏性变更时，先走降级流程（降为 Experimental + 公告）再改 | 可以直接升级；升 minor 时读 CHANGELOG 的 BREAKING 段 |
| **Experimental** | 可随时改、删、拆，不承诺任何兼容；升级风险自负 | 锁版本；用到就包一层自己的适配层 |
| **Deprecated** | 本身仍按 Stable 兼容，但必须给替代符号与迁移路径；删除只发生在 minor 版本边界，且 CHANGELOG 必须带 BREAKING 段 | 立刻迁到 replacement，别等删 |

**降级是承诺的兑现方式，不是违约**：一个 Stable 包要改坏行为时，正确做法是先
降为 Experimental 并在 CHANGELOG 公告，而不是直接改——直接改才是违约。

## 什么算 breaking

```
breaking = 改已有导出符号的签名 / 改可观测语义 / 改默认值 / 删导出符号
```

不算 breaking 的（additive 允许）：

- 新增导出符号、新增方法（且新方法给零值默认实现，零值调用方不受影响）；
- 新增错误值（调用方按 `errors.Is` 判定，未识别的错误值走默认分支）；
- 内部实现替换（等价、不改变可观测行为的重写）与性能优化；
- 向文档已声明语义收敛的 bug 修复（fail-closed 收口到既有契约、修复「谎报」
  的信封口径等）。

算 breaking 的：

- 已有导出符号改签名（哪怕参数可选化）；
- 改可观测语义（SQL 生成形态、错误分类、分页信封口径、方言返回值格式等）；
- 删导出符号；
- 改默认值（调用方不传就走的那个值——默认值是对外承诺的一部分）。

## 本仓承诺

本仓无嵌套模块（仅根 `go.mod`），生产包共 13 个，清单全覆盖。
下表 `since` 列即**承诺起点**（当前级别承诺自哪一版起生效），与
`api-lifecycle.yaml` 逐行严格一致（`--check-compat-doc` 门禁核对）：

| 包 | 级别 | since | 说明 |
|---|---|---|---|
| `.`（包名 `gormx`） | Stable | v0.21.0 | GORM 客户端封装根包：同一 minor 线内只 additive（v0.21.0 BREAKING 安全默认：默认 Logger 改 Warn、集群副本池字段改 fail-fast） |
| `crud` | Stable | v0.20.0 | 框架无关 CRUD 泛型 Service/Repository：同一 minor 线内只 additive（v0.20.0 BREAKING 删旧非事务钩子与 WithNotFoundErr） |
| `gormrepo` | Stable | v0.6.1 | GORM 仓储实现：同一 minor 线内只 additive |
| `migrate` | Experimental | v0.16.1 | 裸 SQL 建表/升级执行器，不承诺兼容，升级风险自负 |
| `sqlitedrv` | Experimental | v0.12.1 | opt-in 纯 Go sqlite 驱动入口，不承诺兼容 |
| `postgresdrv` | Experimental | v0.18.0 | opt-in PostgreSQL 驱动入口（Open + OpenCluster 主从读分拆，additive #383），不承诺兼容 |
| `scoper` | Experimental | v0.11.3 | 行级 scope 双轨面，不承诺兼容，升级风险自负 |
| `datatypes` | Experimental | v0.11.3 | 泛型 JSON 列类型（新包），不承诺兼容 |
| `tenant` | Experimental | v0.20.0 | 多租户强制谓词注入（新包），不承诺兼容（v0.20.0 缺租户 fail-closed：FromContext 返回 ok，回调报 ErrNoTenant） |
| `auditseal` | Experimental | v0.24.0 | GORM 审计行哈希链密封宿主件（新包，#480），不承诺兼容，升级风险自负 |
| `internal/sqlident` | Experimental | v0.11.14 | internal 白名单正则单源，外部不可 import |
| `internal/sqltext` | Experimental | v0.11.14 | internal 顶层切分单源，外部不可 import |
| `internal/openconfig` | Experimental | v0.21.0 | internal OpenOption 解析/装配单源，外部不可 import |

本波无 Deprecated 包，也无已标 `// Deprecated:` 的导出符号，`symbols` 段留空。
后续符号退役按四件套登记（`since` / `remove` / `reason` / `replacement`），
`remove` 到期未删即门禁红。

## 分级依据（2026-12-09 实测）

定级不靠拍脑袋，逐包核两把尺：**实测下游消费方** + **历史 breaking**。

消费方口径：`/Users/zhangyi/XiaomiMiMoProjects/oekit` 下除 `gormx` 自身外的
全部 git 仓，逐仓扫 HEAD 源码里 `github.com/oekit/gormx` 及其子包的 Go import
（伞仓 `oekit/matrix.go` 的 BOM 元数据字符串不算 import）；「仓数 + import
文件数」均写入 `api-lifecycle.yaml` 的 `reason`，测试文件单列。`since` 逐包按
口径书第二节单一公式复算（最后已公告 breaking 的下一发布版；从无 breaking 则
取首次落地发布版）。

- **根包 `.`**：1 个消费仓 / 2 个生产 import 文件（`oekit/data`：gormx/generic.go、
  gormx/shell.go）。破坏史：v0.8.0 OpenPureGoSQLite 移出根包、v0.9.0
  WithConnectionPool 参数顺序、v0.11.12 审计批（IntSoftDelete.Scan fail-closed
  / 分页溢出回显 / ILIKE LOWER 改写）、v0.14.0 OpenMySQL fail-fast（⚠ 行为面）、
  v0.16.2 DateBucket MySQL 统一返回文本；v0.17.0 仅 additive；v0.21.0
  BREAKING 安全默认（默认 Logger 改 Warn、集群副本池字段改 fail-fast）。⇒ 承诺自
  **v0.21.0**（最后 breaking 的下一发布版）起算。
- **crud**：2 个消费仓 / 12 个生产 import 文件（`oekit/data` 9 +
  `oekit/hertz/crudh` 3），本仓消费面最大。破坏史含 v0.11.12（#154 标识符
  白名单 fail-closed、#155 Page 入口归一）、v0.20.0 BREAKING（删除旧非事务
  钩子 `SetBeforeUpdate`/`SetAfterUpdate`/`SetBeforeDelete`/`SetAfterDelete`
  及双执行顺序，删除 `WithNotFoundErr`；仅保留 `Set*Tx` 事务感知钩子与
  `WithErrMapper` 唯一错误映射入口）。⇒ 承诺自 **v0.20.0** 起算。
- **gormrepo**：1 个消费仓 / 1 个生产 import 文件（`oekit/data`：gormrepo/shell.go）。
  最后已公告 breaking 为 **v0.6.0**（主键泛型化 `ID comparable`）；#194/#195
  （v0.11.15）与 BatchCreate 事务化（v0.17.0）均属向文档已声明语义收敛的修复。
  ⇒ 承诺自 **v0.6.1** 起算。
- **migrate**：oekit 工作区直接消费 0 仓 / 0 文件，且历史 breaking 明确
  （v0.12.1 SplitStatements 签名 +error、v0.16.0 删无 ctx 入口 Run）⇒
  **Experimental**；最后 breaking v0.16.0 的下一发布版为 v0.16.1，`since` 记
  v0.16.1。
- **sqlitedrv**：oekit 工作区生产消费 0 仓 / 0 文件（仓内测试自用不计），
  v0.12.0 BREAKING 删迁移别名 OpenPureGoSQLite ⇒ **Experimental**，`since` 记
  下一发布版 v0.12.1。
- **postgresdrv**：oekit 工作区生产消费 0 仓 / 0 文件（仓内测试自用不计），
  #374 新落地 ⇒ **Experimental**，`since` 记首次落地发布版 v0.18.0。
- **scoper / datatypes / tenant**：scoper 与 tenant 为 0 消费仓 / 0 文件 ⇒
  **Experimental**（scoper 自落地无已公告 breaking，`since` 记 v0.11.3；
  tenant v0.20.0 BREAKING：缺租户由隐式 Default 改 fail-closed，`FromContext`
  返回 `(string, bool)` 并新增 `Lookup`，回调无租户且未 `WithoutScope` 报
  `ErrNoTenant`，`since` 记 v0.20.0）；datatypes 有 1 个消费仓（`oekit/data`）
  但 v0.11.3 新落地、判据成熟度低，按「新包默认 Experimental」定级，`since`
  记 v0.11.3——有真实下游且一个 minor 线无破坏，是下一个 Stable 晋升候选。
- **internal/sqlident / internal/sqltext / internal/openconfig**：`internal/` 包
  编译期即禁止模块外 import，外部消费方恒为 0 ⇒ **Experimental**；sqlident /
  sqltext 首次随版发布 v0.11.14，`since` 记 v0.11.14；openconfig 首次随版发布
  v0.21.0，`since` 记 v0.21.0。

> 口径边界：本表只统计 oekit 工作区内可复算的 Go import。矩阵外的下游若出现，
> 应先把该仓纳入同一口径统计，再按「有真实下游 + 接口面定型」评估晋升，而不是
> 凭感知把 Experimental 提前写成 Stable。

## 门禁怎么跑

```bash
# 判据脚本住治理仓 matrix-tools；本仓 data/matrix_tools_ref 钉不可变 SHA
python3 <matrix-tools>/scripts/api_lifecycle_gate.py --repo . --check-compat-doc
```

本仓 CI 的 `api-lifecycle` job 按 `data/matrix_tools_ref` 声明的 40 位 commit
SHA 取判据脚本（不按分支名取源），再跑门禁（含 `--check-compat-doc`，核对本
文件承诺表与 `api-lifecycle.yaml` 的 level / since 逐行一致）+ 门禁自测。判据
覆盖三面：清单 ↔ 包注释 `// 生命周期: <级别>` 标记 ↔ 全部生产包目录，双向判
差；新增包不登记、标记缺失/重复/与清单不一致、since 形态非法、reason 为空都
会判红。

## 新增/变更包的纪律

- 新增生产包 ⇒ 同步登记 `api-lifecycle.yaml` + 在 package doc 紧邻 `package`
  声明前的注释块加且仅加一行 `// 生命周期: <级别>`；
- 改 Stable 包的导出签名或可观测语义 ⇒ 先按降级流程处理（降 Experimental +
  CHANGELOG 公告），或把变更攒到下一个 minor 并在 CHANGELOG 写 BREAKING；
- 删包 ⇒ 同步删清单登记（门禁会报幽灵登记）。
