# P1 修复复验

`fc81b21..f4b4c43` 通过 R4、R6、R7 的限定验收。原有 [P0 复验](./authnly-p0-recheck.md) 和 [P2 历史结果](./authnly-p2-results.md) 保留。当前承诺见 [README](../README.md)。

## #06 缺陷清单增补

本次把七个审核编号逐项关联到常规测试。一个编号可能包含多个反例，也可能与原有 C3、C4 重叠。原登记的 9 个运行时问题和 1 个版本修复保持原口径，不累加覆盖率。`e50ae88` 迁入前的历史仍未知。

| 旧版和失败交错 | 修复与可重放证据 |
| --- | --- |
| R1 · `361dfa6` 全部登出后在补偿前上线，派生 access 仍有效 | `953e2c8` 提交 refresh 后才激活 access。[三后端与两种轮换](../storage/lifecycle_test.go) |
| R2 · `361dfa6` 省略默认字段或截断时间后，签发失败残留有效 access 或无法轮换 | `953e2c8` 回读暂存快照，失败和换代不覆盖后来者。[第三方 Store](../storage/login_test.go) |
| R3 · `361dfa6` 旧表可点读，按主体撤销漏行 | `29e6f1f` 按 JSON 补缺省索引并统一 SQLite 字节表示。[重复迁移、替换和消费](../storage/database/migration_test.go) |
| R4 · `fc81b21` 发布和等待各 10,000 次，归零时重用 WaitGroup，复现 DATA RACE 和 panic | `0bc72a2` 同一把锁保护接收和计数，只有等待者才创建通知通道。[并发、跨批次、取消和关闭](../core/async_event_test.go) |
| R5 · `361dfa6` 自动续期借出对象，拒写后仍延寿 | `f9d3e15` 修改独立副本。[写失败及原截止时间](../storage/access_test.go) |
| R6 · `fc81b21` 在 A 暂存后完成 B/S，再写 R，旧 R 能替换 B。拒写新 access 会让旧 refresh 单独失效。首次登录也收到替换事件 | `32922d1` 激活后按同一份列表选择 access 和关联 refresh。[联动开关、首次与部分替换、毫秒回读、非轮换换绑](../storage/login_test.go) |
| R6 补查 · `fc81b21` 显式主体撤销在枚举后发生轮换，遗漏后继并返回成功 | `32922d1` 与联动登出共用复查。[一轮晚到、连续 32 轮和访问范围](../storage/lifecycle_test.go) |
| R7 · `fc81b21` 两个读者拿到相同状态，仅把 TTL 改短，旧写仍能延长至一小时 | `f4b4c43` 写入时把实际期限保存到 ExpiresAt，内存后端删除重复的期限容器。[初始永久或一小时，缩至一分钟](../storage/contract_test.go) |

## #12 操作表增补

| 操作 | 成功条件与失败边界 |
| --- | --- |
| Publish、Flush、Close | 接收任务时计数加一，取消发送或回调完成只减一次。空闲即成功，归零关闭本批通知，下一批不能重新阻塞旧等待者。关闭先禁止接收，故归零后没有未完成的发送。取消等待不取消任务，Close 可重试。回调内无期限等待自身仍可能自锁 |
| Login、LoginWithRefresh | 同主体、全新键、完整 AtomicStore、正常完成且无过期或其他操作。暂存不参与排序。每次清退只删较小的有效 access。最后一次激活后的扫描能看到所有幸存者，且每个配对都先写 refresh，因此联动时落选链也会清除。只保证终态。联动关闭时旧 refresh 仍可用 |
| 清退、补偿和事件 | 写入前失败保留旧对。激活后先条件撤销旧 refresh，再删落选 access。已换绑时不按旧列表删除，仍有不同活记录时返回冲突。清退失败按本次签发身份尝试补偿，取消请求不取消补偿。已完成的删除不恢复。至少一次有效 access 删除成功才通知 Replaced，部分删除失败时没有 Login。没有跨键事务或严格一次事件保证 |
| RevokeRefreshByLoginID、LogoutByLoginID | 枚举与删除之间可产生后继。两者最多清理并复查 32 轮，仍有剩余返回 ErrTokenInvalid，不发完成事件。显式撤销只针对 refresh。联动登出清空后才删 access。32 是现有工作量上限，未证明它是最小值 |
| SaveTokenState、CAS、Renew | 内置后端在副本中取显式期限和正 TTL 对应期限的最小值，二者均无才永久。截止时间改变会改变快照。原子检查分别依赖内存锁、Redis 原值脚本和 SQL 条件更新。延长有效期需用新快照并更新显式期限。续期竞争测试统一推进 Manager 与 Store 时钟，另用[错开一分钟的时钟](../storage/access_test.go)验证回读的较早期限 |

**保留边界**　普通 Store 仍需串行化。第三方 Store 截断纳秒时，不保证同一刻度内后登录者胜出。冻结在整毫秒加 42 ns，复用 `compactStore` 连续签发 a/r、b/s，实测旧 a/r 按键胜出。中断遗留或外部直接消费的 access 与暂存状态难以区分，需按主体撤销。R7 覆盖升级后由 Store 写入的期限，未覆盖外部直接改 TTL、旧 JSON 未记录的期限和相同快照重签。

**删减与成本**　去掉每次 Flush 的等待协程、重复 Close 分支、登录前撤销分支和内存中重复的到期字段。保留单会话的暂存回读及撤销 CAS，两者分别防止低精度下的错误补偿和换绑误删。这些额外操作影响登录与替换，不计入单次鉴权基准。

## 本地验收

- 双模块依赖校验、tidy 差异、格式、构建、vet、乱序 race、lint、govulncheck 及临时 workspace 联测通过。根模块覆盖率 70.0%，gRPC 71.2%。未改依赖或导出签名。两轮独立静态复核最终通过。
- 定向用例在 memory、miniredis、SQLite 和 core 上通过 5 轮乱序 race。隔离副本中冻结时钟，并发签发 8 对不同键，逐对检查两种凭证的有效性一致且恰好一对有效，三后端各过 10 轮 race。另跑 P2 实验包。PostgreSQL 16.16 和 MariaDB 11.4.14 的 [TestDialect](../storage/database/dialect_test.go) 通过。隔离 Redis 7.4.12 拒绝旧 CAS，实测剩余 59.998 秒。未运行远端 CI、MySQL 或 Redis Cluster。有限交错不等于全调度证明。

```sh
GOWORK=off go test -race -shuffle=on -count=5 -run 'TestAsyncEventBus|TestSubjectRevocationRescan|TestSingleSession|TestCASRejects|TestConcurrentAutoRenew|TestStoreDeadline|TestLogout|TestReissueBeforeAccess|TestPairedIssuance|TestNonRotating' ./storage ./core
```

[主基准原始输出与验证摘录](./testdata/f4b4c43-p1.txt) 使用同一[基准文件](../plugins/authenticate_bench_test.go)和[脚本](../.github/scripts/bench-auth.sh)，默认内存单次有效 access，单协程。原始 A、修复前 P、修复后 B 按 APB/BPA 交替 10 轮，每次 1 秒。另测自动续期、并发、多令牌、miniredis 和 SQLite 各一次，只检查运行和分配。

| 版本 | ns/op 中位数 [范围] | B/op | 分配次数 |
| --- | ---: | ---: | ---: |
| 原始 527d069 | 424.15 [417.6–441.1] | 896 | 9 |
| 修复前 fc81b21 | 370.65 [365.5–376.4] | 664 | 7 |
| 修复后 f4b4c43 | 372.15 [367.9–387.0] | 664 | 7 |

本轮相对修复前中位耗时增加 0.40%，两组范围重叠，分配不变。相对原始版为 1.140×，未达 100×。按 SPEC §1 统计，生产 5,179 行（+16）、测试 6,902 行（+451）、示例 1,427 行，全库 13,508 行，未达减半目标。本次仅验收审核报告列出的修复，迁入前历史与全量不变量证明仍有缺口。
