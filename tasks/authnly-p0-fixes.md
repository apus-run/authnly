# 三项 P0 修复验收

2026-12-23。依据 #13–#20 的 Docker 审核。所有构建、格式、测试、静态检查和消融均在 Docker Linux/arm64、Go 1.27.5 中执行。工作区原有授权、Redis 删除重试、数据库过期删除及测试改动均保留。本轮基准是含这些改动的输入快照，见归档的 before.manifest。

## 修复与回归

| 问题 | 修复前失败 | 最小修复与验收 |
| --- | --- | --- |
| 分步扫描跨过期遗漏后继 | 两个独立 Redis 客户端，在 SMEMBERS 后完成轮换，并让父记录到期。双入口的逻辑到期、物理到期共 4 例漏掉后继，实际 Refresh 成功 | refresh 空扫描包含缺失或过期成员时最多重扫 32 次。先 legacy 后 current，遵循迁移方向。普通未过期扫描保持原流程。TestRedisRevocationAcrossExpiry 覆盖双入口、到期与未到期对照，以及存活的 staff 凭证对。TestRedisRevocationScanExhaustion 验证 32 次耗尽报错且无完成事件 |
| 非轮换 JSON 补偿错误 | 同一合法元数据含空格和 HTML 字符。明确拒写、取消或响应丢失后，miniredis 和 SQLite 的原关联未恢复 | 失败路径选择本次占用或本次提交作为 CAS 预期，仅适配 RawMessage 的持久化紧凑及转义表示。保留全部其他字段比较。TestRefreshFailedActivation 检查实际关联、Metadata、可用性、Session 和事件，含其他客户端接手。TestReusableRefreshCompensation 另验提交响应丢失及独立续期保留 |
| 激活成功后响应丢失留下有效 access | LoginWithRefresh、Refresh 两种模式及单会话 Login 均有失败凭证可用，配对 refresh 激活响应丢失也留下可用 refresh | activateIssued 统一处理新签发激活。后端报错时按签发身份尝试撤销，明确 CAS 未命中不执行补偿。复用 rollbackIssued 的独立清理上下文和条件更新。commitPair 删除不再需要的布尔返回值。原凭证、其他主体、并发重签继续受已有回归保护 |

新增测试及扩展测试均先在修复前执行，确认真实断言失败后才改生产实现。隔离副本从最终实现分别撤掉 Redis 重扫、JSON 表示适配、激活补偿，三组均再次失败。修复版定向测试通过 3 轮乱序 race，包含原有主体重扫耗尽、接手、并发重签和取消用例。新增扫描耗尽测试另过 3 轮 race。

## Docker 证据

[归档](./testdata/p0-fixes.tar.gz)包含红绿日志、单项消融、双模块 race/覆盖率、lint、漏洞扫描、方言测试和源码摘要。before-to-after.patch 仅包含本轮差异，可在 before.manifest 对应树重放。red-tests.patch 可应用于同一输入树，仅加测试，再观察修复前失败。摘要使用各 Go 文件的 SHA-256，清单另取 SHA-256。

- 根模块与 plugins/grpc 的 mod verify、tidy -diff、gofmt、build、vet、乱序 race、golangci-lint v2.16.0 和 govulncheck v1.11.0 均通过，gRPC 与当前 core 的临时 workspace 联测通过。覆盖率为根模块 70.9%、plugins/grpc 71.2%。
- PostgreSQL 16.16、MariaDB 11.4.14 的 TestDialect 通过。真实 Redis 7.4.12 覆盖本次双入口的未过期与逻辑到期交错，4 例通过。物理过期由 miniredis 虚拟时钟验证，未等待真实 Redis 到期。
- 默认有效 access 的单次分配检查仍为 432 B/op、5 allocs/op。仅采一个样本，不作提速或等效结论。
- 本轮生产代码净增 46 行，测试净增 185 行，未新增依赖或公开 Store 能力。完整工作区计数为生产 5193、测试 7600、示例 1427、总计 14220 行，沿用 SPEC 的统计规则。

## 独立审核

Standards 轴为 CLEAN。未发现需要整改的重复、过度设计或兼容性问题。Spec 轴为 CLEAN，核对三项审核反例、C1/C3 和 README 的恢复边界。两名独立审查者均只读，并在 Docker 中补跑 core 和 storage 测试。初验时尚未提交，现已按[本地提交索引](./authnly-commit-index.md)拆分保存，未推送。

## 保留边界

本次保证限于回归及明确模型。普通 Store 的竞争写入仍需调用方串行化。签发需使用新键，完全相同快照的重签无法区分。存储持续不可用、进程中断或补偿本身再次失败时，仍可能残留可用凭证，原错误和补偿错误保留。没有跨键事务保证。

调用方在存储恢复且停止主体新签发后检查主体撤销结果。开启联动时使用 LogoutByLoginID；关闭时先 RevokeRefreshByLoginID 再 LogoutByLoginID。仅撤销 refresh 不能清理已经激活的 access，主体撤销会影响该主体其他会话。#18 的固定换绑调度、#15 的历史补强、#17 的事件顺序断言仍待后续处理。100× 和代码减半目标保持未达标。


后续 #18 的固定换绑与耗尽、#15 的删除前竞争、#17 的事件顺序断言已在 [验收补强](./authnly-18-15-17-evidence.md)中验证。本页保留上一轮的范围及当时统计。
