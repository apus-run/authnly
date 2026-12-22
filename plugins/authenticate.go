package plugins

import (
	"context"

	"github.com/apus-run/authnly/core"
)

// Authenticate 用 Manager 校验 token 并构造认证上下文，要求 token 的 Kind==access。
func Authenticate(ctx context.Context, m *core.Manager, token core.TokenValue) (*core.AuthContext, error) {
	return core.Authenticate(ctx, m, token)
}
