package gin

import (
	"github.com/gin-gonic/gin"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	httpplugin "github.com/apus-run/authnly/plugins/http"
)

type Option = httpplugin.Option
type CookieConfig = httpplugin.CookieConfig

var DefaultCookieConfig = httpplugin.DefaultCookieConfig

var (
	WithTokenName    = httpplugin.WithTokenName
	WithTokenPrefix  = httpplugin.WithTokenPrefix
	WithUnauthorized = httpplugin.WithUnauthorized
	WithQueryToken   = httpplugin.WithQueryToken
	WithCookieConfig = httpplugin.WithCookieConfig
	WithCookieRead   = httpplugin.WithCookieRead
)

func Middleware(manager *core.Manager, opts ...Option) gin.HandlerFunc {
	config := core.DefaultConfig()
	if manager != nil {
		config = manager.Config()
	}
	extractor := httpplugin.NewExtractor(httpplugin.OptionsFromConfig(config, opts...)...)
	unauthorized := extractor.Unauthorized()

	return func(c *gin.Context) {
		if manager == nil {
			unauthorized(c.Writer, c.Request)
			c.Abort()
			return
		}
		token, ok := extractor.ExtractToken(c.Request)
		if !ok {
			unauthorized(c.Writer, c.Request)
			c.Abort()
			return
		}
		auth, err := plugins.Authenticate(c.Request.Context(), manager, token)
		if err != nil {
			unauthorized(c.Writer, c.Request)
			c.Abort()
			return
		}
		c.Request = c.Request.WithContext(core.WithAuth(c.Request.Context(), auth))
		c.Set("auth", auth)
		c.Next()
	}
}
