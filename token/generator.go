package token

import (
	"errors"
	"fmt"
	"time"
	"uuid"

	"github.com/apus-run/authnly/pkg/option"
	galatoken "github.com/apus-run/gala/components/token"
)

const (
	DefaultSimpleLength = galatoken.DefaultSimpleLength
	TiktokTokenLength   = galatoken.TiktokTokenLength
	TiktokCharset       = galatoken.TiktokCharset
	HashRandomBytesLen  = galatoken.HashRandomBytesLen
	TimestampRandomLen  = galatoken.TimestampRandomLen

	DefaultTokenName = "token"
)

type TokenStyle string

const (
	TokenStyleSimple    TokenStyle = "simple"
	TokenStyleTimestamp TokenStyle = "timestamp"
	TokenStyleUUID      TokenStyle = "uuid"
	TokenStyleHash      TokenStyle = "hash"
	TokenStyleJWT       TokenStyle = "jwt"
	TokenStyleTiktok    TokenStyle = "tiktok"
)

type TokenConfig struct {
	JWTIssuer    string        `json:"jwt_issuer"`
	JWTSecretKey string        `json:"jwt_secret_key"`
	JWTAudience  []string      `json:"jwt_audience" `
	JWTAlgorithm string        `json:"jwt_algorithm"`
	JWTExpiry    time.Duration `json:"jwt_expiry" `

	TokenPrefix string     `json:"token_prefix" `
	TokenStyle  TokenStyle `json:"token_style"`
	TokenName   string     `json:"token_name"`

	SimpleTokenLength int `json:"simple_token_length"`
}

func DefaultTokenConfig() TokenConfig {
	return TokenConfig{
		JWTIssuer:    DefaultIssuer,
		JWTSecretKey: DefaultJWTSecret,
		JWTAlgorithm: DefaultJWTAlgorithm,
		JWTExpiry:    DefaultJWTExpiry,
		TokenStyle:   TokenStyleSimple,
		TokenName:    DefaultTokenName,

		SimpleTokenLength: DefaultSimpleLength,
	}
}

func NewTokenConfig(opts ...option.Option[TokenConfig]) *TokenConfig {
	config := DefaultTokenConfig()

	option.Apply(&config, opts...)

	return &config
}

func WithTokenConfig(config TokenConfig) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		WithJWTIssuer(config.JWTIssuer)(c)
		WithJWTSecretKey(config.JWTSecretKey)(c)
		WithJWTAudience(config.JWTAudience...)(c)
		WithJWTAlgorithm(config.JWTAlgorithm)(c)
		WithJWTExpiry(config.JWTExpiry)(c)
		WithTokenPrefix(config.TokenPrefix)(c)
		WithTokenStyle(config.TokenStyle)(c)
		WithTokenName(config.TokenName)(c)
		WithSimpleTokenLength(config.SimpleTokenLength)(c)
	}
}

func WithJWTIssuer(issuer string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if issuer == "" {
			issuer = DefaultIssuer
		}
		c.JWTIssuer = issuer
	}
}

func WithJWTSecretKey(secretKey string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		c.JWTSecretKey = secretKey
	}
}

func WithJWTAudience(audience ...string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		c.JWTAudience = append([]string(nil), audience...)
	}
}

func WithJWTAlgorithm(algorithm string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if algorithm == "" {
			algorithm = DefaultJWTAlgorithm
		}
		c.JWTAlgorithm = algorithm
	}
}

func WithJWTExpiry(expiry time.Duration) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if expiry == 0 {
			expiry = DefaultJWTExpiry
		}
		c.JWTExpiry = expiry
	}
}

func WithTokenPrefix(prefix string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		c.TokenPrefix = prefix
	}
}

func WithTokenStyle(style TokenStyle) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if style == "" {
			style = TokenStyleSimple
		}
		c.TokenStyle = style
	}
}

func WithTokenName(name string) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if name == "" {
			name = DefaultTokenName
		}
		c.TokenName = name
	}
}

func WithSimpleTokenLength(length int) option.Option[TokenConfig] {
	return func(c *TokenConfig) {
		if length <= 0 {
			length = DefaultSimpleLength
		}
		c.SimpleTokenLength = length
	}
}

type Generator[T any] interface {
	GenerateToken(userID string, data T) (string, error)
}

type TokenGenerator[T any] struct {
	style     TokenStyle
	generator Generator[T]
}

func NewTokenGenerator[T any](opts ...option.Option[TokenConfig]) *TokenGenerator[T] {
	cfg := NewTokenConfig(opts...)
	tg := &TokenGenerator[T]{style: cfg.TokenStyle}
	switch cfg.TokenStyle {
	case TokenStyleJWT:
		tg.generator = NewJwtManager[T](cfg.jwtConfig())
	case TokenStyleSimple, TokenStyleTimestamp, TokenStyleHash, TokenStyleTiktok:
		tg.generator = galatoken.NewTokenGenerator[T](
			galatoken.WithTokenStyle(galatoken.TokenStyle(cfg.TokenStyle)),
			galatoken.WithSimpleTokenLength(cfg.SimpleTokenLength),
		)
	}
	return tg
}

func (tg *TokenGenerator[T]) GenerateToken(userID string, data T) (string, error) {
	// Authnly's UUID credentials have always used random UUIDv4.
	if tg.style == TokenStyleUUID {
		return uuid.NewV4().String(), nil
	}
	if tg.generator == nil {
		return "", fmt.Errorf("%w: %s", ErrUnsupportedTokenStyle, tg.style)
	}
	value, err := tg.generator.GenerateToken(userID, data)
	if errors.Is(err, galatoken.ErrGenerateToken) {
		return "", fmt.Errorf("%w: %w", ErrGenerateToken, err)
	}
	return value, err
}
