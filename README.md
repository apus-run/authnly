# Authnly

[![CI/CD](https://github.com/apus-run/authnly/actions/workflows/ci.yml/badge.svg?branch=main)](https://github.com/apus-run/authnly/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/apus-run/authnly.svg)](https://pkg.go.dev/github.com/apus-run/authnly)
[![Go Report Card](https://goreportcard.com/badge/github.com/apus-run/authnly)](https://goreportcard.com/report/github.com/apus-run/authnly)
[![GitHub Release](https://img.shields.io/github/v/release/apus-run/authnly?label=release)](https://github.com/apus-run/authnly/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-yellow.svg)](LICENSE)

**Authentication, stateful.**

Authnly 是面向 Go 应用的、有状态的现代身份认证与会话引擎，与具体 Web 框架解耦。它以服务端 `TokenState` 为统一状态模型，提供登录态管理、会话控制、凭证刷新、在线设备管理与认证审计能力。

核心边界：

```text
token    生成 token、签发 JWT、解析 JWT、校验 JWT
core     管理统一 TokenState（access/refresh/nonce）、Session、授权判断、事件发布、认证上下文
storage  保存统一 TokenState 与 Session
plugins  接入 net/http、gin、gRPC 等框架
audit    将认证事件转换为结构化审计记录
```

## Ecosystem

- **Authnly** — *Authentication, stateful.* 专注有状态认证与会话控制。
- **Authzly** — *Authorization, simplified.* 专注权限与策略授权。

两个项目可完全独立使用，也可无缝组合。通过实现 `core.Authorizer` 接口并使用 `core.WithAuthorizer` 注入 `core.Manager`，即可将 Authzly 的权限与策略判断接入 Authnly 的认证流程。

## 能力总览（三阶段）

- **v1 核心**：`Login` / `Logout` / `GetTokenState` / `Renew` / Session / 授权 `Check*`，以统一 `TokenState` 为登录态模型。
- **第二阶段扩展**：RefreshToken、Nonce 防重放、在线 token 查询与按设备踢下线、DistributedSession、`AsyncEventBus`、`rbac` helper——全部通过 `core.Manager` 的方法直接调用。
- **第三阶段适配与审计**：`plugins/grpc`（server + client 拦截器）、`audit`（结构化审计监听器，默认 slog 输出）。

## 升级到 v0.2.1

v0.2.1 是安全补丁版本。根模块和 `plugins/grpc` 均要求 **Go 1.27.5 或更高版本**。请同步更新本地和 CI 工具链，升级依赖后重新构建并部署应用，以包含标准库和网络依赖的修复。公开 API 和存储结构保持兼容。

本次补丁将两个模块的 `golang.org/x/net` 升至 v0.64.0，根模块的 `quic-go` 升至 v0.59.1，gRPC 子模块的 `google.golang.org/grpc` 升至 v1.83.2。

### v0.2 系列的兼容性

- `token` 复用 `gala/components/token` 生成随机令牌和签发、解析 JWT。默认仍生成 16 位 simple 令牌，UUID 仍使用 v4，JWT 保留原有的 `data` 字段和默认签发者 `hurry-app`。
- HTTP 和 Gin 中间件共用 `gala/components/authn` 的认证流程。两者仍通过 `core.Manager` 查询服务端登录态，只接受有效的 access 令牌。刷新、撤销、Nonce 和 Session 继续由 Authnly 管理。

## 安装

在应用的 Go Module 中安装或升级到最新稳定版。

```bash
go get github.com/apus-run/authnly@latest
```

使用 gRPC 时，可单独安装拦截器模块，它会自动引入所需版本的 Authnly。

```bash
go get github.com/apus-run/authnly/plugins/grpc@latest
```

Authnly 已公开发布，可直接安装，无需配置 `GOPRIVATE` 或 GitHub 凭据。

查看 [核心 API](https://pkg.go.dev/github.com/apus-run/authnly/core)、[令牌 API](https://pkg.go.dev/github.com/apus-run/authnly/token) 和 [gRPC 拦截器 API](https://pkg.go.dev/github.com/apus-run/authnly/plugins/grpc)。如需固定版本，可将 `@latest` 换成 `@v0.2.1` 等已发布版本。

## 基本用法

```go
package main

import (
	"context"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"
	"github.com/apus-run/authnly/token"
)

func main() {
	ctx := context.Background()

	store := memory.NewStore()
	manager := core.NewManager(store)

	generator := token.NewTokenGenerator[any](
		token.WithTokenStyle(token.TokenStyleSimple),
	)

	tokenStr, err := generator.GenerateToken("1001", nil)
	if err != nil {
		panic(err)
	}

	state, err := manager.Login(ctx, "1001", core.TokenValue(tokenStr))
	if err != nil {
		panic(err)
	}

	_ = state
}
```

`core.Manager` 不生成 token，也不解析 JWT。调用方先用 `token.TokenGenerator` 或 `token.JwtManager` 生成 token 字符串，再调用 `core.Manager.Login` 保存服务端登录态。

## JWT 作为 TokenValue

```go
jwtManager := token.NewJwtManager[map[string]string](
	token.WithSecretKey(os.Getenv("AUTHNLY_JWT_SECRET")),
)

jwtToken, err := jwtManager.GenerateToken("1001", map[string]string{
	"tenant": "acme",
})
if err != nil {
	panic(err)
}

state, err := manager.Login(ctx, "1001", core.TokenValue(jwtToken))
if err != nil {
	panic(err)
}

_ = state
```

JWT 是 token 的一种表达形式。服务端是否承认该 token 登录，由 `core.Store` 中的 `TokenState` 决定。

示例需导入 `os` 并设置 `AUTHNLY_JWT_SECRET`。新部署请使用随机密钥，HS256、HS384 和 HS512 分别至少使用 32、48 和 64 字节。可用 `token.GenerateJWTSecret(32)` 为 HS256 一次性生成密钥，安全保存并供所有实例共用。

升级时，配置的密钥短于上述长度会沿用 v0.1 的签发和验签方式，建议尽快轮换。实现按配置一次选定验签方式，验签失败即返回错误。

## 第二阶段能力

第二阶段能力都是增量启用，默认不改变第一版登录态行为，且全部通过 `core.Manager` 直接调用（不再有独立的 RefreshManager / NonceManager）：

- RefreshToken：`Manager.LoginWithRefresh` 签发，`Manager.Refresh` 换新。`core.Manager.Login` 默认不会签发 refresh token。
- Nonce：`Manager.GenerateNonce` 生成、`Manager.ConsumeNonce` 消费。`core.Config.RequireNonce` 默认是 `false`。
- OnlineManager：`Manager.ListTokenStates` 查询在线 token，`Manager.LogoutByDevice` 按设备踢下线，`Manager.MarkOnline` / `MarkOffline` 维护在线投影。
- DistributedSession：复用现有 `Session`，在 Redis/database store 下由同一 `LoginSubject` 实现跨实例共享。
- AsyncEventBus：`core.NewAsyncEventBus` 实现现有 `core.EventBus` 接口，可通过 `core.WithEventBus` 注入。
- RBAC helper：`rbac.Authorizer` 是可选包，实现 `core.Authorizer`。

access token、refresh token 和 server-side `TokenState` 的关系：

- access token 是客户端访问受保护接口时携带的凭证（`Kind=access` 的 `TokenState`）。
- refresh token 只用于换新 access token（`Kind=refresh` 的 `TokenState`），不应该用于普通接口鉴权。
- 统一 `TokenState` 是服务端是否承认该 token 的最终依据，通过 `Kind` 区分用途、`Status` 表达 active/revoked/consumed。

## RefreshToken

```go
store := memory.NewStore()
manager := core.NewManager(store)

result, err := manager.LoginWithRefresh(ctx, "1001", "access-token", "refresh-token")
if err != nil {
	panic(err)
}

refreshed, err := manager.Refresh(
	ctx,
	result.RefreshState.Token,
	"next-access-token",
	core.WithNextRefreshToken("next-refresh-token"),
)
if err != nil {
	panic(err)
}

_ = refreshed
```

`core` 仍然不生成 token。调用方可以继续使用 `token.TokenGenerator`、`token.JwtManager` 或业务自己的签发器生成 access token 和 refresh token 字符串。

每次签发请使用全新的凭证。库检查同一请求内的冲突，不维护跨请求的凭证使用历史。轮换一旦占用旧 refresh，即使后续步骤失败也不能用旧值重试。非轮换模式会尝试释放占用。

配对签发先暂存不可用的 access，提交 refresh 后才激活 access 并发布登录事件。Store 需保留暂存记录的 `consumed` 状态和临时 JSON 标记，激活后 `Metadata` 恢复为业务值。激活写入返回错误时，库会按本次签发身份尝试撤销已生效的写入，保留原错误与补偿错误。失败可能留下不可用记录，`ListTokenStates` 跳过这类 access。无过期时间时需通过主体撤销或存储清理移除。

使用内置 Store 或完整转发 `core.AtomicStore` 的包装器，才能在并发更新时有条件地提交或释放占用。只转发 `core.Store` 的实现仍可串行使用，跨客户端并发时需自行串行化刷新与撤销。

### 单会话替换

`Concurrent=false` 时，同一主体使用不同新键登录，按 `CreatedAt` 和存储键选出胜者。正常完成的登录在无故障、无过期、无其他写入时恰好留下一个有效 access。开启 `RevokeRefreshOnLogout` 时仅保留胜者的关联 refresh，关闭时旧 refresh 仍能换取 access。重叠请求可能返回已经被替换的凭证。

- 内置 Store 保留纳秒精度。时钟相同或回退时，创建时间按已观察到的最大值递增 1 ns，到期仍按实际时钟计算。第三方 Store 若截断时间，同一刻度内的顺序由存储键决定，后一次登录不保证胜出。
- 单会话普通登录也会暂存 access。暂存期间不参与清退。若进程中断或直接通过 Store 消费 access，残留的 `consumed` 记录与在途签发无法区分，需按主体撤销残留关联。
- 新凭证激活前登录写入失败，旧 access 和 refresh 都保留。共享 Session 可能已经创建或续期。激活后先撤销落选的 refresh，再删除落选的 access。清退失败会尝试撤销本次签发，已撤销或删除的记录不恢复。
- 首次登录不发 `EventReplaced`。一次清退中至少一项有效 access 的删除返回成功才发一次，成功登录再发 `EventLogin`。并发清退可能重复通知。

Redis 列表在 refresh 扫描结果为空且存在已到期或缺失成员时，最多重扫 32 次，以免把轮换父记录到期误当作清空。耗尽返回错误，不发布撤销完成事件。

显式按主体撤销 refresh 不受联动开关影响。它和开启联动的全部登出最多清理并复查 32 轮，仍有剩余时返回 `ErrTokenInvalid`。

## Nonce 防重放

```go
store := memory.NewStore()
manager := core.NewManager(
	store,
	core.WithConfig(core.Config{
		TokenName:    "token",
		Timeout:      core.DefaultConfig().Timeout,
		Concurrent:   true,
		RequireNonce: true,
	}),
)

nonce, err := manager.GenerateNonce(ctx, core.WithNoncePurpose("login"))
if err != nil {
	panic(err)
}

state, err := manager.Login(ctx, "1001", "access-token", core.WithNonce(nonce))
if err != nil {
	panic(err)
}

_ = state
```

同一个 nonce 只能被成功消费一次。重复消费会返回 `core.ErrNonceReplayed`。`RequireNonce` 只要求成功消费，主体与用途由业务校验。登录失败不会恢复已消费的 nonce。仅实现 `core.Store` 时，对 nonce 调用 `Renew` 返回 `core.ErrUnsupportedKind`，避免普通写入恢复已消费的状态。

## 在线 token 与按设备踢下线

```go
_, _ = manager.Login(ctx, "1001", "ios-token", core.WithDevice("ios"))
_, _ = manager.Login(ctx, "1001", "web-token", core.WithDevice("web"))

states, err := manager.ListTokenStates(ctx, "1001")
if err != nil {
	panic(err)
}

err = manager.LogoutByDevice(ctx, "1001", "ios")
if err != nil {
	panic(err)
}

_ = states
```

按设备登出仅从未过期的 access 查找关联 refresh。access 已过期时，仍可用 `RevokeRefreshToken` 撤销指定 refresh。多个 access 共享同一个 Session，最后一次同步的 TTL 生效，可能早于其他 access 到期。

## 令牌期限与条件更新

内置 Store 在写入副本时把显式 `ExpiresAt` 与 Store 时钟加正 TTL 中较早的期限保存到 `ExpiresAt`，两者都没有才是永久。仅调整 TTL 时，如果实际截止时间提前，旧快照就会失效。直接使用 Store 时，用回读的快照做 CAS，若要延长有效期需同时更新新状态的显式期限。Manager 与 Store 应使用同一时钟。

这项保证覆盖升级后通过 Store 写入的期限。旧数据未记录在 JSON 中的物理期限、外部直接更改数据库过期列或 Redis 键 TTL，以及快照完全相同的重签，不能仅靠字段比较识别。

## Redis 存储范围

默认键布局用于单实例 Redis。Redis Cluster 上，令牌和旧消费标记可能分属不同槽，读取和写入都会返回 `CROSSSLOT`。共用 hash tag 会改变键名并把数据集中在同一槽，不能直接兼容现有数据。当前不支持跨槽操作。

## 数据库存储迁移

`storage/database` 使用 GORM `AutoMigrate` 建表。使用数据库 store 时，在创建 `core.Manager` 前调用一次：

```go
store := database.NewStore(provider)
if err := store.Migrate(ctx); err != nil {
	panic(err)
}
```

access、refresh 和 nonce 共用 `token_states` 表，Session 存在 `sessions` 表。旧库升级前请停写并备份。`Migrate` 补齐缺列，按 `state_json` 回填 NULL 或空串的 `kind` 和 `login_type`。JSON 也缺省时分别采用 `access` 和 `login`。遇到无法解码的记录会报错，修复数据后可重新执行。

MySQL 方言的新表使用 `utf8mb4_bin` 区分主体。旧表的 `login_id` 或 `login_type` 使用非二进制排序规则时，`Migrate` 会在执行 DDL 前报出列名。升级前请停写、备份并核对原表定义。以下示例适用于默认列定义，已在 MariaDB 11.4 验证。

```sql
ALTER TABLE sessions
  MODIFY login_id VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL,
  MODIFY login_type VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin NOT NULL;
ALTER TABLE token_states
  MODIFY login_id VARCHAR(255) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin,
  MODIFY login_type VARCHAR(64) CHARACTER SET utf8mb4 COLLATE utf8mb4_bin;
```

完成后重新运行 `Migrate`。排序规则变更无法恢复过去已合并的主体数据，请核查受影响的 Session 和令牌归属。可将 `AUTHNLY_TEST_POSTGRES`、`AUTHNLY_TEST_MARIADB` 设为专用测试库的 DSN，运行 `go test -tags integration -count=1 -run TestDialect ./storage/database`，测试会迁移表并写入数据。

## gRPC 拦截器

`plugins/grpc` 是独立 go module（避免给核心库引入强制的 gRPC 依赖），提供 server 端校验与 client 端注入：

```go
import authngrpc "github.com/apus-run/authnly/plugins/grpc"

// server：校验 metadata 中的 token（默认键 "authorization"），要求 Kind==access
srv := grpc.NewServer(grpc.UnaryInterceptor(authngrpc.UnaryServerInterceptor(manager)))

// client：把 token 注入 outgoing metadata，默认从 core.TokenFromContext 取
conn, _ := grpc.NewClient(target,
	grpc.WithUnaryInterceptor(authngrpc.UnaryClientInterceptor(
		authngrpc.WithTokenSource(func(ctx context.Context) (core.TokenValue, bool) {
			return "access-token", true
		}),
	)),
)
```

认证通过后，handler 内可用 `core.RequireSubject` / `core.RequireLoginID` 读取主体。认证失败返回 `codes.Unauthenticated`。一元与流式拦截器都保留公开的令牌错误提示，存储故障统一返回 `not login`，不向客户端发送底层错误详情。

## 审计事件

`audit` 包把 `core.Event` 映射为结构化 `AuditEvent`（独立的 `AuditEventType`），通过实现 `core.Listener` 注册到事件总线，默认 slog 输出：

```go
import "github.com/apus-run/authnly/audit"

bus := core.NewEventBus() // 或 core.NewAsyncEventBus()，监听器异常不影响主流程
bus.Register(audit.New(audit.NewSlogSink(nil)))
manager := core.NewManager(store, core.WithEventBus(bus))
```

默认 `SlogSink` 只用 `token_fp` 记录令牌指纹，不输出 `Detail`。登录、登出事件可能带有明文 access，包括刷新期间触发的登录事件。自定义监听器和 Sink 需自行脱敏，避免把凭证写入 device、IP 或其他业务字段。

`AsyncEventBus` 在发布时固定监听器列表。请求取消后，已入队事件仍会携带原上下文投递。队列满时发布会等待空位或上下文取消。单个工作协程在监听器内向同一满队列再次发布可能自锁，请避免这种重入或给嵌套发布设置超时。

发布前已取消的请求直接跳过。入队与取消同时就绪时可能入队。`Flush` 等待下一次空闲，包括正在等队列空位的发布者，持续发布可能延长等待。空闲时即使上下文已取消也返回成功。取消等待不撤回已接收的事件。`Close` 先拒绝新发布，再等待并关闭队列，取消后可重试。回调内不要无限期等待同一总线的 `Flush` 或 `Close`。

## net/http 中间件

HTTP 与 Gin 处理器可继续使用 `core.RequireLoginID` 和 `core.AuthFromContext`。接入 Gala 的代码也可通过 `authn.FromContext[*core.AuthContext](r.Context())` 读取同一份身份信息。认证失败默认返回 401，可通过 `WithUnauthorized` 自定义响应。

```go
package main

import (
	"net/http"

	"github.com/apus-run/authnly/core"
	authnhttp "github.com/apus-run/authnly/plugins/http"
	"github.com/apus-run/authnly/storage/memory"
)

func main() {
	manager := core.NewManager(memory.NewStore(), core.WithConfig(core.Config{
		TokenName:   "Authorization",
		TokenPrefix: "Bearer",
		Timeout:     core.DefaultConfig().Timeout,
		Concurrent:  true,
	}))

	mux := http.NewServeMux()
	mux.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
		loginID, err := core.RequireLoginID(r.Context())
		if err != nil {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_, _ = w.Write([]byte(loginID))
	})

	http.ListenAndServe(":8080", authnhttp.Middleware(manager)(mux))
}
```

## gin 中间件

```go
import (
	"github.com/gin-gonic/gin"
	authngin "github.com/apus-run/authnly/plugins/gin"
)

router := gin.New()
router.Use(authngin.Middleware(manager))
router.GET("/me", func(c *gin.Context) {
	loginID, err := core.RequireLoginID(c.Request.Context())
	if err != nil {
		c.AbortWithStatus(401)
		return
	}
	c.String(200, loginID)
})
```

## 示例

更多完整示例：

- [`examples/admin`](examples/admin)：Gin + HTMX + SQLite 后台，完整串联 nonce、access/refresh、Gin middleware、RBAC、Session、在线设备、踢下线和异步审计；token store 可切换 memory/SQLite。
- `examples/basic`
- `examples/refresh-token`
- `examples/nonce`
- `examples/online-manager`
- `examples/audit`
- `plugins/grpc`（拦截器用法见该模块的 `interceptor_test.go`）

## 暂不做

- OAuth2
- SSO
- RBAC 数据库表
- 纯无状态 JWT 模式

## Session 数据操作

Session 保持显式保存：`Set`、`SetMulti`、`Remove`、`Clear` 修改快照，调用 `Manager.SaveSession` 持久化并处理错误。新增 `GetString`、`GetBool`、`GetInt`、`GetInt64`、`Keys`、`Size`、`IsEmpty`。

```go
session.SetMulti(map[string]any{"theme": "dark", "visits": int64(42)})
if err := manager.SaveSession(ctx, session); err != nil {
    return err
}
visits := session.GetInt64("visits")
_ = visits
```

数据方法与序列化可并发使用。不要复制已使用的 Session 值，也不要并发写公开字段或修改 `Get` 返回的可变值；用 `Clone` 获取独立容器快照。Clone 递归复制 map、slice、array，保留类型和容器循环引用；自定义 struct/pointer 仍由调用方管理。

从 JSON 恢复的数字使用 `json.Number` 保留精度，类型化 getter 可跨 memory、Redis、database 使用。直接对 `Get` 的结果断言 `float64` 的调用方应改用 getter，或显式处理 `json.Number`。整数 getter 支持精确的十进制和科学计数表示（如 `1000.0`、`1e3`），对非整数、越界与非数值返回 0。

## Token Cookie

使用 Cookie 的浏览器应用应保护登录、刷新和注销等写操作。参见 [后台示例](examples/admin/main.go)，它使用 `authn.NewOriginGuard()` 包裹整个路由器，跨站 POST 会返回 403。业务应用可按需配置受信任的前端来源。

Cookie 的读取、写入和清理复用 `plugins/http.CookieConfig`；Gin 提供同名类型与默认配置。默认 Path=/、HttpOnly=true、SameSite=Lax。使用 HTTPS 时配置 Secure=true。

```go
import authnhttp "github.com/apus-run/authnly/plugins/http"

cookies := authnhttp.DefaultCookieConfig()
cookies.Name = "access"
cookies.Secure = true

handler := authnhttp.Middleware(manager, authnhttp.WithCookieConfig(cookies))(next)
_ = handler

// Login / Refresh 成功后，将调用方持有的明文 token 写入 Cookie。
if err := cookies.SetTokenCookie(w, state.Token, manager.Config().Timeout); err != nil {
    return err
}

// Logout 成功后，以相同 Name / Path / Domain 清理浏览器凭证。
if err := cookies.ClearTokenCookie(w); err != nil {
    return err
}
```

Cookie 写入原始 token，不拼 Header 前缀。正 TTL 设置浏览器期限，TTL≤0 创建浏览器会话 Cookie；服务端有效性仍由 Manager 判断。`WithCookieRead(false)` 可关闭 Cookie 来源，不影响 Header；Header 仍优先于 Cookie，URL query 仍须显式启用。

显式 `WithCookieConfig` 的空 Name 在读写两侧均使用默认名 `token`；未指定 CookieConfig 时，读取仍沿用 TokenName。Path 必须为绝对路径。写入前验证 Cookie 内容和配置；SameSite=None 必须同时启用 Secure，`__Secure-` / `__Host-` 名称必须满足其属性约束。后台示例的登录、刷新、注销和撤销 refresh 已使用这些工具。

完整实现 `AtomicStore` 且不轮换 refresh 时，同一 refresh token 的并发刷新也会先原子占用，未取得执行权的请求不修改 access。签发失败时，按占用或已提交的快照尝试恢复原关联，不覆盖并发撤销。恢复仅接受本次占用或提交的快照，兼容 JSON 紧凑化及转义，保留并发续期、接手和撤销。进程中断或补偿本身失败时可能残留占用或可用凭证。需待存储恢复并停止该主体的新签发后重试主体撤销。开启联动时用 `LogoutByLoginID`；关闭时还需先调用 `RevokeRefreshByLoginID`。仅撤销 refresh 无法清理已激活的 access。主体撤销会影响该主体其他会话，错误仍须处理。

Session 序列化会拒绝可见对象图中的循环引用并返回 JSON 错误，包括 Session 自引用和相互引用；自定义 JSON/Text marshaler 仍负责自身的编码逻辑。

## CI/CD

推送到 `main` 和向 `main` 提交 Pull Request 会自动运行 CI。手动发布时会针对本次选定的提交重新运行同一套检查。工作流使用 Go 1.27.x 与最新稳定版分别检查根模块和 `plugins/grpc`，包括依赖一致性、格式、编译、静态分析和竞态测试。gRPC 模块还会通过临时 Go Workspace 与当前核心代码进行集成测试。

**四个矩阵任务都必须通过 `govulncheck`。** 任一模块在任一 Go 版本上发现静态调用图可达的已知漏洞，或扫描命令执行失败，CI 都会失败。仅在导入包或依赖模块中发现、没有可达调用路径的告警会列入日志，不阻断发布。

从仓库根目录运行与 CI 相同的扫描命令。

```bash
(
  set -e
  export GOWORK=off CGO_ENABLED=1
  for module in . plugins/grpc; do
    (cd "$module" && go run golang.org/x/vuln/cmd/govulncheck@v1.11.0 -scan=symbol -show=verbose ./...)
  done
)
```

### 手动发布

1. 在 GitHub 打开 [Actions → Release](https://github.com/apus-run/authnly/actions/workflows/release.yml)，点击 **Run workflow**，选择 `main`。
2. 在 `version` 填写两个模块共用的新版本号，例如 `v0.2.2` 或 `v0.3.0-rc.1`。默认勾选 `dry_run`，只执行演练，不会推送提交、标签或创建 Release。
3. 正式发布时取消勾选 `dry_run` 并运行。工作流会重新执行所有检查，只有本次检查通过才会发布。

四个 CI 任务通过后，工作流在临时 Git 仓库中生成根模块的版本和校验和，将 gRPC 的依赖更新到该版本，再次编译、测试和扫描 gRPC。检查失败时不会推送任何标签。

正式发布会将 gRPC 依赖更新提交与 `vX.Y.Z`、`plugins/grpc/vX.Y.Z` 两个标签一起原子推送。如果 `main` 已前进或标签已存在，发布会停止。随后工作流验证两个模块都可通过公共 Go 代理匿名安装、编译且包含 MIT 许可证，再创建两个 GitHub Release。预发布版本不会设为 Latest。

**请勿手动推送版本标签。** 标签推送不再触发发布，Go 公共代理仍可直接收录标签。若标签已推送而后续安装验证或 Release 创建失败，请在原运行中选择 **Re-run failed jobs** 重试，避免移动或复用已发布的标签。

## 开源许可证

Authnly 采用 [MIT License](LICENSE) 开源许可证。
