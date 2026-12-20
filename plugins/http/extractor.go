package http

import (
	"net/http"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/pkg/option"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/gala/components/authn"
)

type Extractor struct {
	opts   options
	lookup plugins.TokenLookup
}

func NewExtractor(opts ...Option) Extractor {
	extractor := Extractor{
		opts: options{
			tokenName:        core.DefaultTokenName,
			authorizationKey: plugins.DefaultAuthorizationKey,
			readCookie:       true,
			cookieConfig:     DefaultCookieConfig(),
		},
	}
	extractor.opts.cookieConfig.Name = ""
	option.Apply(&extractor.opts, opts...)
	if extractor.opts.tokenName == "" {
		extractor.opts.tokenName = core.DefaultTokenName
	}
	if extractor.opts.authorizationKey == "" {
		extractor.opts.authorizationKey = plugins.DefaultAuthorizationKey
	}
	if extractor.opts.cookieConfig.Name == "" {
		extractor.opts.cookieConfig.Name = extractor.opts.tokenName
	}
	extractor.lookup = plugins.TokenLookup{
		TokenName:        extractor.opts.tokenName,
		TokenPrefix:      extractor.opts.tokenPrefix,
		AuthorizationKey: extractor.opts.authorizationKey,
	}
	if extractor.opts.allowQuery {
		// 显式 opt-in：在安全默认顺序之后追加 query 来源。
		extractor.lookup.Order = append(append([]plugins.Source{}, plugins.DefaultOrder...), plugins.SourceQuery)
	}
	return extractor
}

// OptionsFromConfig 把 core.Config 中与 token 提取相关的字段翻译成 Option，
// 置于用户 opts 之前以便被覆盖。供中间件在装配处把领域配置映射到提取器。
func OptionsFromConfig(config core.Config, opts ...Option) []Option {
	return append([]Option{
		WithTokenName(config.TokenName),
		WithTokenPrefix(config.TokenPrefix),
	}, opts...)
}

func (e Extractor) ExtractToken(r *http.Request) (core.TokenValue, bool) {
	if r == nil {
		return "", false
	}
	getters := plugins.Getters{Header: r.Header.Get}
	if e.opts.readCookie {
		getters.Cookie = func(string) string {
			value, _ := authn.TokenFromCookie(e.opts.cookieConfig.Name)(r)
			return value
		}
	}
	getters.Query = func(name string) string {
		value, _ := authn.TokenFromQuery(name)(r)
		return value
	}
	return e.lookup.Resolve(getters)
}

func (e Extractor) Unauthorized() func(http.ResponseWriter, *http.Request) {
	if e.opts.unauthorized != nil {
		return e.opts.unauthorized
	}
	return func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}
}
