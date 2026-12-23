# P1 复验 · #13–#15

2026-12-22 · 从 `4098a5e` 开始，仅改测试和文档。[SPEC](./spec-authnly-simplification.md) · [Issues](./authnly-simplification-issues.md) · [对照结果与重放脚本](./testdata/p1-13-15.tar.gz)

## #13　全部登出与刷新

[TestLogoutAndRefresh](../storage/lifecycle_test.go) 在一次刷新中插入一次完整的同主体登出。两个 Manager 在 memory 共享一个 Store，在 miniredis 和同一 SQLite 文件上分别使用两个连接池。A/R 为原始凭证，B 为新 access，提交的 refresh 在轮换时为 S，复用时仍为 R。默认开启刷新时删除旧 access。每行都验证 A 失效、同 ID 的 staff 凭证对仍有效。失效的 refresh 必须在实际换取 access 时返回不存在或已撤销，后端错误不算通过。先核对原 access，再用仍有效的 refresh 换发新 access，鉴权并核对主体。

| 登出位置 | 开启联动，刷新结果及仍有效凭证 | 关闭联动，轮换 | 关闭联动，复用 |
| --- | --- | --- | --- |
| 占用 R 后，含仅转发 Store 的对照 | 失败，无 | 成功，B/S | 成功，B/R |
| 暂存 B 后，或提交 refresh 的 CAS 前 | 失败，无 | 失败，无 | 失败，R |
| 提交 refresh 后，激活 B 前 | 失败，无 | 失败，无 | 失败，R |
| 激活 B 后，刷新返回前 | 成功，无 | 成功，S | 成功，R |

**保持性。** 固定主体和有限条初始链。只允许一次成功的联动登出、有限次刷新及其补偿，使用默认的 `Concurrent=true`。每次签发使用新键，完整转发 AtomicStore。假设无过期、无存储故障，按主体枚举覆盖全程存在的记录，含暂存和占用，删除成功移除匹配记录。以下推导适用于该模型的任意有限交错。

1. [清理 refresh](../core/manager.go) 最终复查为空。仅该登出能删除 refresh。刷新补偿只改变状态或关联，最终复查期间没有其他删除者。故所有初始 R 在空扫描开始前已删除。复用、占用和恢复均不能插入缺失键。
2. [轮换](../core/refresh.go) 先暂存 S，再验证父占用，最后按暂存快照激活。若父已删，验证失败。若验证通过，S 在父删除前已存在。按链深归纳，能通过父检查的后继也必在最终空扫描前被删除，否则它贯穿空扫描，与枚举前提矛盾。删后 CAS 不能激活，晚到且未通过检查的暂存记录不可用。
3. B 在任何成功提交前已暂存。故能激活的 B 在随后清理 access 前已存在，已删则无法激活，未删则被清理。其他主体不在匹配集合内。超过 32 轮仍未清空时登出报错，不满足成功前提。

5 个原子边界 × 2 种轮换 × 2 种联动 × 3 后端为 60 例，另有 12 例普通 Store 占用对照。已有 TestSubjectRevocationRescan 覆盖晚到后继和耗尽。隔离副本把激活 CAS 换成 SaveTokenState，联动开启、提交后登出的 6 例全部出现 B 可鉴权。**实现层任意调度仍未决**，包括多次并发登出、单会话清退交错和 Redis 分步枚举跨过期边界。普通 Store 仍需调用方串行化。

## #14　部分失败与补偿

[故障测试](../storage/login_test.go) 在目标写入前拒写，或取消真实请求后调用后端。另一个 Manager 使用有效上下文检查凭证和 Session。两种错误均须保留原错误链，失败方仅允许表中事件。另一方的事件独立。

| 注入点和变化量 | 终态及依据 |
| --- | --- |
| 提交后激活前，轮换 | A 已删除，R 已消费，B 未激活。未再使用的 S 由 rollbackIssued 比对签发身份后撤销。若同伴先用 S 签发 C/T，S 已消费，补偿跳过它，C/T 仍有效。仅 EventLogout |
| 同一位置，复用 | A 不恢复，B 不可用。补偿只对已提交快照执行 CAS。无人接手则恢复 R 原关联，同伴已换取 C 则快照不匹配，保留 R→C。两种情况都检查关联并实际重试。仅 EventLogout |
| 单会话清退删掉一个旧 access 后，第二次删除失败 | 预置两个普通登录。单发或配对的新登录均报错，已删项不恢复，另一旧项存活。故障前同伴以允许并发的配置另发一对，键不同，清退列表和本次补偿都不含它。失败方新 access 和配对 refresh 均不可用。仅 EventReplaced |

以上逐项推导要求写入明确未生效，补偿读写可用，除表中同伴外没有其他写者。均检查既有 Session 标记保留，允许已执行的 TTL 同步、删除、消费、事件和不可用暂存记录保留。不同配置混用的故障例不套用 C4 正常单赢家结论。已写入但响应丢失、补偿本身失败和多重故障仍未决。

TestRefreshFailedActivation 为 2 种轮换 × 2 种接手情况 × 2 种故障 × 3 后端共 24 例。TestSingleSessionPartialReplacement 为 2 种登录 × 2 种故障 × 3 后端共 12 例。仅将两处清理上下文改为继承请求取消后，3 例关联未恢复，3 例 S 可再次刷新，6 例新 access 仍能鉴权。

## #15　按根因核对

**可核实范围内有 33 个运行时根因，33 个有回归测试。** 配置修复另计 1/1。按导致错误的状态转移或数据表示去重，后端、调度、入口和重复报告不另计。未发现已确认但无测试的条目。缺少原仓未合入缺陷、已删除引用及远端完整记录，不能推算全历史覆盖率。

- [基线 9 项](./authnly-simplification-issues.md)保留 Session 故障后残留登录、PostgreSQL upsert、普通 Store 续期重置 nonce、自动续期误拒、主体登出漏后继、并发多赢家、MariaDB 排序规则、满队列注册阻塞、gRPC 暴露错误。B1、B2 需要专用库，沿用上轮实测。
- [审核及后续新增 9 项](./authnly-p0-p2-review.md)按机制归并。R1 提前激活使补偿失效，区别于 C3 漏扫后继。R2 缺省值和时间截断同属未按持久化快照比较。R3 旧表索引、R4 等待者复用、R5 失败前修改借出对象各一项。R6 清退时机及关联选择计一项，首次误发替换事件同属未依据实际清退结果判定。显式撤销漏后继并入原 C3。R7 快照漏期限、回调前未隔离返回值、随机源报错未传播各一项。#13、#14 的临时变体不增加分母。
- **迁入前新增 15 项**见下表。相邻 better-token 非浅克隆有 14 个可达提交，末版 `2d87bf9d17f950dfa148b9294a9904b520b50c06` 与 `e50ae88` 的 73 个 Go 路径全部对应。仅替换模块导入路径后，66 个文件逐字相同，其余涉及示例、测试和 gRPC 包注释。原仓远端查询返回 404，不能确认本地记录之外的范围。

前四行用 `c4156b0 → 3836620`，其余用 `13e93dd → 2d87bf9`。各行在左版失败，右版和当前版通过。按仓库当前模块依赖和 Go 1.27.5 隔离源码变量，未复原旧依赖环境。测试名省略 Test，未单独标链接的用例在[存储契约](../storage/contract_test.go)。

| 根因 | 生成规则与最小旧反例 | 当前 CI 回归 |
| --- | --- | --- |
| 明文存储键 | 改变凭证及引用，登录后原文可点读 | [NoPlaintextTokenAtRest](../core/tokenhash_test.go) |
| 默认日志写原文 | 换 token 类别，单事件输出原文 | [SlogSinkFingerprintsCredentials](../audit/audit_test.go) |
| 默认读取 Query | 空或自定名称，仅 Query 有值就被选中 | QueryIsOptIn |
| 忽略条件更新行数 | 触发器模拟竞争者已消费，本次更新零行仍成功 | [ConsumeNeedsOneUpdatedRow](../storage/database/store_test.go) |
| Redis 消费标记与读取分离 | 消费后点读或列表仍显示有效，拒绝鉴权后可重放 | ConsumedStateVisibleEverywhere、RejectedAuthDoesNotResetNonce |
| Redis 主体拼接冲突 | 移动冒号分界，`(a:b,c)` 与 `(a,b:c)` 互相覆盖 | SubjectIsolation |
| 配对凭证别名 | 登录两键相同或换发新旧键交叉，成功但覆盖原凭证 | RefreshKindsStayDistinct、RefreshAliasValidationHasNoSideEffects |
| Session 续期整值写回 | 读取后插入并发更新，登录覆写新值 | SessionTTLDoesNotOverwrite |
| 未拒绝 revoked | 各后端保存已撤销 nonce，消费成功 | RevokedNonceRejected |
| 先消费后判种类 | access 当 nonce 使用后无法鉴权，现同时检查 refresh | NonceWrongKindLeavesAccessUsable |
| Session 浅拷贝 | 保存后改嵌套切片污染后续读取 | SessionSnapshotsDetachNestedData |
| 旧快照直接写回 | 读后登出再续期复活，扩展到自动续期及上下线 | UpdatesCannotUndoLogout |
| JSON 数字舍入 | 跨后端往返丢失 2⁵³+1 | SessionTypedNumbersAcrossStores |
| 复用刷新未占用 | 首个请求删除 A 前再用 R，两个请求都进入刷新 | [NonRotatingRefreshReleasesFailedClaim](../storage/contract_test.go) 固定删除前交错，NonRotatingRefreshLoserCannotInvalidateWinner 保留提交前交错 |
| Session 并发读写无锁 | 同键 Set 与 Get 报竞态，扩展到克隆和序列化 | [SessionMethodsConcurrentWithSerialization](../core/session_test.go) |

20 个探针中，后一组 13 个失败合并两对重复根因，得到 11 项。三项在对照中未观察到退化的检查为鉴权种类、单会话复用刷新和一般并发消费。旧版无派生键时，直接写派生键的撤销探针不作依据。初始化、功能新增、配置搬迁、重构、示例和依赖更新未发现额外可确认修复。仅有新测试、没有旧失败的兼容性线索仍排除。

## 复验

```sh
GOWORK=off go test -race -shuffle=on -count=3 -run '^Test(LogoutAndRefresh|RefreshFailedActivation|SingleSessionPartialReplacement|QueryIsOptIn|NonceWrongKindLeavesAccessUsable)$' ./storage
out=$(mktemp -d)
tar -xzf tasks/testdata/p1-13-15.tar.gz -C "$out"
bash "$out/data/replay" ../better-token
```

专项 3 轮通过。归档保留逐例计数、两组消融失败、历史探针及结果矩阵。历史重放需要原仓，日常测试无需原仓。双模块依赖、格式、构建、vet、乱序 race、lint、govulncheck 及 gRPC 与当前核心联测通过，覆盖率 70.8% / 71.2%。本轮未跑远端 CI、真实服务或性能基准。


## #15 后续验收补强

[2026-12-23 Docker 补验](./authnly-18-15-17-evidence.md)将原归档 TestReusableClaim 的删除前竞争交错并入普通 CI，覆盖三个后端和三种原有失败模式。仅把非轮换占用延后至删除之后，9 例全部检出竞争方成功和事件副作用。当前实现通过三轮乱序 race。重新执行原 20 个历史探针，五版结果与本页归档矩阵一致，使用当前依赖与 Go 1.27.5。

33/33 是本页原 P1 已核实范围内“存在相关回归”的计数。原始调度在普通 CI 中可重放、历史失败证据和完整性质证明分别核对。本次没有新增生产修复，不扩大根因分母或宣称未知历史已覆盖，后续 P0 的独立证据仍见其验收记录。
