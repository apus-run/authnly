package gin

import (
	"net/http"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/authnly/core"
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
	wrap := httpplugin.Middleware(manager, opts...)
	return func(c *gin.Context) {
		var authenticated *http.Request
		wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			authenticated = r
		})).ServeHTTP(c.Writer, c.Request)
		if authenticated == nil {
			c.Abort()
			return
		}
		c.Request = authenticated
		auth, _ := core.AuthFromContext(authenticated.Context())
		c.Set("auth", auth)
		c.Next()
	}
}
