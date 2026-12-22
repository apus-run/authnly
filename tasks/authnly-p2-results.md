# P2 鉴权消融与验收 · 2026-12-22

默认内存、单次有效 access 的同期中位耗时 **458.55 → 403.10 ns/op**，**1.138×**，耗时下降 12.1%。100× 需要 ≤ 4.5855 ns/op，未达标。每次分配 **896 → 664 B，9 → 7 次**。主要收益来自去掉一次深拷贝。

| Go 行数 | 原始 527d069 | P1 a84dcce | 生产候选 4369ea6 | 含实验和回归 9eb362e | 目标 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 生产 | 5,008 | 5,118 | 5,080 | 5,080 | ≤ 2,504 |
| 全库 | 11,065 | 12,242 | 12,255 | 12,608 | ≤ 5,532 |

按各提交的 `git ls-files '*.go'` 排除空行及整行 // 注释，生产另排除测试和 examples。P2 生产净减 38 行，测试及实验增加 404 行。较原始基线生产多 72 行，全库多 1,543 行，两个减半目标均未达标。原版测试和非测试示例已达 6,057 行，保留独立断言、种子和示例。历史证据沿用 P1，已核实配置修复 1/1，基线运行时反例 9/9。可追溯的 15 个提交没有能直接归因的业务修复，迁入前历史未知。下面的反例用于否决候选或限定支持范围，不计入已修复数。

## #09–#11 逐项对照

Apple M4 Pro，darwin/arm64，Go 1.27.5，关闭 workspace 和 race。每组 10 轮，奇数 AB、偶数 BA。主基准固定 [同一文件](../plugins/authenticate_bench_test.go)，在原始归档仅补入该文件。执行 [单次脚本](../.github/scripts/bench-auth.sh)，GOMAXPROCS=1，每次 1 秒，退出成功且恰一条正值。下表为中位数 [最小–最大]，单位 ns/op。行数按当轮 B 快照，含当时已有的回归用例。各轮独立比较，倍数不能相乘。

| 组 · A → B | A | B | A/B | B 的生产 / 全库 | 取舍 |
| --- | --- | --- | ---: | ---: | --- |
| a09 · p1 → clone | 480.50 [471.5–488.1] | 396.95 [392.3–405.2] | 1.210 | 5118 / 12287 | 验证直接交还独立快照，合入下一项 |
| a09b · clone → owned 256a410 | 401.30 [394.5–405.5] | 399.25 [395.8–402.7] | 1.005 | 5114 / 12283 | 登录和读取共用明文注入 |
| a10 · owned → trim 8890b96 | 399.45 [394.8–401.9] | 396.65 [392.4–406.6] | 1.007 | 5113 / 12288 | 查询只在派生键时去空白，补旧状态断言 |
| a11 · trim → auth 8e49abd | 394.75 [390.8–417.1] | 394.20 [390.5–403.5] | 1.001 | 5109 / 12284 | 共用 UTC 时间复制 |
| a11b · auth → ttl 6995373 | 393.25 [388.1–402.0] | 388.20 [384.4–395.0] | 1.013 | 5097 / 12272 | memory 只比较有效截止时间 |
| a11c · ttl → renew e370c2b | 388.35 [384.6–401.5] | 387.60 [385.4–397.4] | 1.002 | 5091 / 12266 | 复用剩余 TTL |
| a11d · renew → hex | 390.20 [388.1–398.5] | 396.35 [392.6–409.8] | 0.984 | 5089 / 12264 | 撤回 EncodeToString，每次多 64 B 和一次分配 |
| a11e · renew → final 4369ea6 | 395.60 [389.6–435.0] | 396.45 [386.0–440.2] | 0.998 | 5080 / 12255 | 刷新共用检查与键，默认路径不调用 Refresh |
| a12 · orig 527d069 → final | 458.55 [453.6–482.0] | 403.10 [400.8–407.4] | 1.138 | 5080 / 12255 | 最终验收 |

orig 和 p1 均为 896 B / 9 次，hex 为 728 B / 8 次，其余均为 664 B / 7 次。重叠区间内的微小变化不作为独立提速证据。

- **快照边界。** 内部 login、getTokenState 和冲突重读成功时均已返回独立快照。仅在完成持久化和关联后替换其 Token。nonce、refresh 返回值仍复制。第三方 Store 可保留 Save 的指针并借出读取结果。[TestBorrowedTokenIsolation](../storage/access_test.go) 覆盖续期开关及可变字段。在 final 分别删去 login 或 getTokenState 的末次复制，前者再次查询找不到令牌，后者污染凭证或快照。该串行用例不保证借出对象并发可写。
- **规范化。** 去空白具有幂等性，派生函数对纯空白返回空键，保留 ErrEmptyToken。明文返回仍独立去空白，登录、刷新和 nonce 还需保留空输入错误、别名校验和事件语义。删去读取后的 Normalize，缺省 kind、status、LoginType 的旧记录报 token invalid。沿用 [HTTP/Gin](../plugins/adapters_test.go)、[gRPC](../plugins/grpc/interceptor_test.go) 与 [凭证键测试](../core/tokenhash_test.go) 验证来源选择、无回退及存储引用。
- **到期与刷新。** 内存写入及 CAS 对独立副本取 TTL 截止与显式到期的较早者，二者皆无才永久。锁内消费只改消费状态和时间，不改截止时间，故读时一次比较足够，到点即失效。刷新预读与占用后均检查缺失、kind、状态及到期，仅预读清理过期键。保留两次检查以处理期间的变化。
- **停止依据。** final 的独立 2 秒 alloc_space 采样中 TokenState.Clone 累计占 70.38%，含内存 Store 读取的 35.08%。Store 需要保护自身可变状态，Manager 需要兼容借出快照，公开 NewAuthContext 需独立复制 Metadata 与时间。继续删减已遇到反例，或需改变所有权约定。保留派生键、撤销读取和 CAS，无放行缓存。采样不能推出理论下界。

## #12 分场景复测

[BenchmarkModes](./testdata/p2/modes_test.go) 使用同一对 orig / final，GOMAXPROCS=4，10 轮交替，每次 1 秒。仅并发项调用 RunParallel，数值表示吞吐折算。自动续期仅开启 AutoRenew，ActiveTimeout 仍为 0。多令牌按序循环。均不计入主指标。

| 场景 | 原始 ns/op | 候选 ns/op | 倍数 | 中位 B/op · 次/op |
| --- | --- | --- | ---: | --- |
| 自动续期 | 1156.5 [1150–1176] | 1094 [1088–1129] | 1.057 | 1704 · 19 → 1472 · 17 |
| 并发同键 | 317.95 [313.2–331.2] | 252.25 [250–255.9] | 1.260 | 896 · 9 → 664 · 7 |
| 256 个令牌 | 397.85 [395.4–402.1] | 331.70 [330.5–334.1] | 1.199 | 896 · 9 → 664 · 7 |
| miniredis | 37607.5 [36920–38681] | 37352.5 [37033–38483] | 1.007 | 2570 · 41 → 2337.5 · 39 |
| SQLite | 22030.5 [21955–23208] | 22059.5 [21884–22302] | 0.999 | 8515.5 · 134 → 8282 · 132 |

## #11 设备撤销 · 已撤回

[BenchmarkDevice](./testdata/p2/device_test.go) 在 e370c2b 上对照逐个扫描与一次预读关联表。每个会话各一对凭证，混合组从目标设备起交替分配。独立数据、GOMAXPROCS=1、每轮一次批量撤销、AB/BA 各版 10 次。下表为中位数，完整范围和分配见归档 device.txt、redisdevice.txt。miniredis 数据包含进程内服务端开销。

| 会话 / 命中 | memory µs | miniredis ms | Store 调用 | Redis 串行往返 |
| --- | ---: | ---: | ---: | ---: |
| 1 / 1 | 2.50 → 2.52 | 0.627 → 0.659 | 4 → 4 | 10 → 10 |
| 1 / 1 混合 | 4.21 → 2.90 | 0.564 → 0.629 | 4 → 4 | 10 → 10 |
| 10 / 10 | 14.19 → 8.42 | 4.88 → 3.58 | 31 → 22 | 73 → 46 |
| 10 / 5 | 11.48 → 6.73 | 2.68 → 2.01 | 16 → 12 | 38 → 26 |
| 100 / 100 | 697.06 → 58.17 | 63.61 → 28.89 | 301 → 202 | 703 → 406 |
| 100 / 50 | 461.75 → 47.83 | 37.82 → 15.22 | 151 → 102 | 353 → 206 |
| 1000 / 1000 | 132976.83 → 948.21 | 3364.74 → 324.20 | 3001 → 2002 | 7003 → 4006 |
| 1000 / 500 | 103465.92 → 725.58 | 2369.32 → 166.24 | 1501 → 1002 | 3503 → 2006 |

往返按[实际命令序列](../storage/redis/store.go)推导。仅 v2 索引非空，无重试、冲突或过期。每次 Find 有两次 SMEMBERS 和一次 MGET，每次 Delete 有 MGET 和 EVAL。命中 k 个时，扫描 k+1 → 2 次，均删除 2k 个键，故往返 3+7k → 6+4k。miniredis 的 commands/op 包含每次删除脚本内部的 5 次 redis.call，全部样本扣除 10k 后与推导相符。

[TestDeviceLogoutOnSharedLegacyIndex](../storage/redis/migration_test.go) 在两版均通过。旧索引 a:b:c 同时包含两组主体，切换联动开关仅影响目标关联 refresh，重复登出总计一次正确的 KickOut。混合组保留其他设备。**反例**见 TestDeviceLateLink，删除 access 后、原实现查询关联前插入引用该键的 refresh，单次预读遗漏它。故放弃该方案，不宣称原实现全程原子。已到期 access 不触发按设备查找 refresh，见 [TestDeviceLogoutAndSharedSessionTTL](../storage/lifecycle_test.go)。

## 后端证据

- [TestResidue](./testdata/p2/residue_test.go) 给同一主体写 100 条，TTL 一分钟，到点后依次测未读、单键 Get、主体 Find。memory 令牌数 100 → 99 → 0，主体索引数 1 → 1 → 0。SQLite 行数 100 → 99 → 0。miniredis 实体已清零，索引成员 100 → 100 → 0。三者均未读到过期状态。非法 Metadata 为单字节 `{`，memory 可原样读回，另两者序列化失败且无记录。保留现有惰性回收和输入契约。
- **B1、B2** 在隔离空库运行 [TestDialect](../storage/database/dialect_test.go)，PostgreSQL 16.16 和 MariaDB 11.4.14 均通过。后者服务器默认 utf8mb4_uca1400_ai_ci，sessions 与 token_states 实际均为 utf8mb4_bin。旧表迁移见 P0，未实测 MySQL。
- **B3 默认布局不支持跨槽。** Redis 7.4.12，三主、无副本，16384 槽正常。直连 7000，`bt:token:k` 在槽 3576，旧标记在 14808，[Get 和 Save](./testdata/p2/cluster_test.go) 均报 CROSSSLOT。实验前缀 `{demo}:p2` 集中到 903，直连所属主节点可登录、轮换、全部登出。此实验没有验证跨节点路由、故障切换或旧数据迁移，未改默认键名。

## 操作与不变量

下表记录 P2 时的行为。后续 #06 缺陷增补和 #12 操作修订见 [P1 修复复验](./authnly-p1-recheck.md)，包括单会话清退、异步等待和有效期限。

检查范围为 Manager 的 25 个导出方法、Store/AtomicStore 及鉴权相关边界。下列推论限于来源可信、不同签发使用新键、主体规范化、存储满足相应接口的前提。除特别说明，终态推论排除额外写入和故障。**完整证明未达标**，仍有两类未决问题，分别是跨客户端任意调度下整条刷新与撤销链的保持性，以及外部存储部分失败、取消与补偿交错后的终态。固定交错、竞态检测与局部证明均不覆盖所有调度。

| 操作 | 证据、保持条件或反例 |
| --- | --- |
| Config、Login、LoginWithRefresh | Config 返回值副本。Session 准备失败在 access 保存之前退出，已消费 nonce 不回滚。单会话按创建时间和键形成全序，只有较小项会被删，最后一次写入后的扫描淘汰余者。refresh 落库失败尝试补偿，不能推出登录事件与全部写入同时提交。[故障](../storage/login_test.go) · [并发](../storage/lifecycle_test.go) |
| GetTokenState、IsValid、Authenticate、Logout · I1/I6 | 缺失、非 active、到点或存储错误均不能放行，Authenticate 再要求 access。有效 nonce 是 IsValid 不等于 access 鉴权的反例。无重签和并发写回时，删除使后续查询缺失。关联撤销失败可能发生于 access 删除后。[契约](../storage/contract_test.go) |
| GenerateNonce、ConsumeNonce、ConsumeTokenState、ConsumeTokenStateOfKind · I2 | 固定一代，初态 active 且成功数 0，原子消费唯一增加成功数并转为 consumed，失效不回到 active。故至多一次，无失效、故障和取消且有调用则恰一次。memory 锁、Redis 原值脚本、数据库条件更新命中且提交分别实现转移。Store 返回转移前快照，Manager 返回消费后副本。用途与主体仅作记录。[续期交错](../storage/nonce_test.go) |
| Renew、MarkOnline、MarkOffline、CompareAndSwapTokenState · I3 | 线上投影只接受 access。全体写者使用 CAS 时更新要求当前值存在、有效期内且与旧值相同，删除使此前提失效，更新不能插入。自动续期冲突只重读一次并复核身份。显式续期先写令牌后同步 Session，后一步失败不保证回滚。普通 Store 拒绝 nonce 续期，其他混合写入需串行化 |
| Refresh、RevokeRefreshToken、RevokeRefreshByLoginID、LogoutByLoginID · I4 | 成功轮换前旧值已被占用，新值先不可用，经检查后条件激活。非轮换提交或释放须仍持有占用。单键撤销校验 kind，按主体撤销只删 refresh。全部登出开启联动时先清 refresh 再删 access，可选删除 Session。清理 32 轮仍有剩余即报错。见 [TestLogoutAndRefresh 与轮换失败重试](../storage/lifecycle_test.go) |
| ListTokenStates、LogoutByDevice、FindTokenStates、DeleteTokenStates · I5 | 依规范化主体与 kind 筛选，空 kind 集表示全部。列表复制未过期 access，不能代替状态校验。设备按关联键撤销，删除中途失败可能部分生效。旧索引碰撞与晚到写入见上 |
| GetSession、SaveSession、DeleteSession、EnsureSession · I5 | 规范化主体定位，缺失读取报错，读写隔离嵌套数据。Ensure 仅修改有效会话寿命，失效才重建。多令牌共用 Session 的最后一次 TTL 可早于另一 access。数值、环和序列化边界见 [Session 测试](../core/session_test.go) |
| SaveTokenState、GetTokenState、DeleteTokenState、Normalize · I6/I10 | 保存可覆盖旧键，故凭证复用不在保证内。Manager 给存储的键与引用均已派生。旧记录补缺省 access、active、login，非空旧标记优先于 active。见 [Redis 迁移](../storage/redis/migration_test.go) 与 [旧 JWT](../token/token_test.go) |
| CheckAuthority、CheckPermission、CheckRole、CheckAny、CheckAll · I7 | 前三者要求上下文身份和非空权限值，授权器只得到 LoginID。Any 在普通拒绝后继续，All 首错即停。对空序列直接走循环后返回，分别拒绝与成功。[短路测试](../core/manager_test.go) |
| Register、Publish、Clear、ListenerCount、Flush、Close 与审计 · I6/I8 | 入队前复制监听器列表，之后注册或清空不改变已排队列表。Close 先禁止新任务，再等待，取消可提前退出。单 worker 满队列中无期限递归发布会等待自身腾空。默认日志使用指纹，业务 Sink 可能收到明文登录事件。[事件](../core/async_event_test.go) · [审计](../audit/audit_test.go) |
| HTTP、Gin、gRPC · I9 | 选定凭证后失败不进入处理器，默认禁 Query，撤销 Header 不回退 Cookie。成功主体一致。故障响应 HTTP 401 或 gRPC Unauthenticated。适配器测试见 #10 |

## 复核与重放

[原始样本与补丁](./testdata/p2/samples.tar.gz) 含 12 组各 20 份输出、执行顺序、汇总、反例与 pprof 文本。解压到空目录后运行 `python3 verifybench` 可复核样本完整性，`python3 stats redisdevice renew onepass` 可重算设备组。时间汇总依次为最小、中位、最大，单位 ns/op。归档中 clone.patch 基于 bfdab0f，hex.patch 与 device.patch 基于 e370c2b，仅用于隔离副本。其余代号见上表。

重放设备实验时，在 e370c2b 的两份临时归档中，仅对 B 应用 device.patch。将当前仓库 [device_test.go](./testdata/p2/device_test.go) 的绝对路径作为 go test 的文件参数。在两目录分别执行 `GOWORK=off GOMAXPROCS=1 go test "$file" -run '^$' -bench '^BenchmarkDevice$' -benchmem -benchtime=1x -count=1`，加 DEVICE_REDIS=1 切换 miniredis。再用 `GOWORK=off go test "$file" -run TestDeviceLateLink -count=1`，A 通过、B 失败。分场景计时同时传入 [modes_test.go](./testdata/p2/modes_test.go) 和 device_test.go，在 orig 和 final 运行 BenchmarkModes，设 4 核与 1s。

本地根模块与 gRPC 分别完成依赖校验、tidy、格式、构建、vet、race 乱序覆盖、lint 和 govulncheck 符号扫描，临时 workspace 联测当前 core。核心、存储和根模块适配器另过 5 轮 race 乱序。实验用例单独执行 `GOWORK=off go test -race -v ./tasks/testdata/p2`，Cluster 用例仅在设置 P2_REDIS 指向隔离集群时运行。没有变更导出接口、依赖、令牌格式或存储结构，未运行远端 CI 矩阵。
