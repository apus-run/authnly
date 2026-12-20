package http

import (
	"context"
	"net/http"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/gala/components/authn"
)

func Middleware(manager *core.Manager, opts ...Option) func(http.Handler) http.Handler {
	config := core.DefaultConfig()
	if manager != nil {
		config = manager.Config()
	}
	extractor := NewExtractor(OptionsFromConfig(config, opts...)...)
	unauthorized := extractor.Unauthorized()

	authenticate := func(ctx context.Context, r *http.Request) (*core.AuthContext, error) {
		token, ok := extractor.ExtractToken(r)
		if !ok {
			return nil, authn.ErrMissingToken
		}
		return plugins.Authenticate(ctx, manager, token)
	}
	middleware := authn.NewMiddleware(authenticate, authn.WithErrorHandler(
		func(w http.ResponseWriter, r *http.Request, _ error) { unauthorized(w, r) },
	))

	return func(next http.Handler) http.Handler {
		return middleware.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth, ok := authn.FromContext[*core.AuthContext](r.Context())
			if !ok || auth == nil {
				unauthorized(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(core.WithAuth(r.Context(), auth)))
		}))
	}
}
