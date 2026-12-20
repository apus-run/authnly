package token

import (
	"fmt"
	"strings"
	"time"
	"uuid"

	"github.com/golang-jwt/jwt/v5"

	"github.com/apus-run/authnly/pkg/option"
	galatoken "github.com/apus-run/gala/components/token"
	"github.com/apus-run/gala/pkg/jwtx"
)

const (
	DefaultJWTSecret    = ""
	DefaultJWTAlgorithm = "HS256"
	DefaultIssuer       = "hurry-app"
	DefaultJWTExpiry    = 7 * 24 * time.Hour
	JWTSecretLength     = 32
)

type Claims[T any] struct {
	Data T `json:"data"`

	jwt.RegisteredClaims
}

type JwtConfig struct {
	SecretKey string
	Issuer    string
	Audience  []string
	Algorithm string
	Expiry    time.Duration
}

func NewJwtConfig(opts ...option.Option[JwtConfig]) *JwtConfig {
	config := DefaultJwtConfig()

	option.Apply(config, opts...)

	return config
}

func DefaultJwtConfig() *JwtConfig {
	return &JwtConfig{
		SecretKey: DefaultJWTSecret,
		Issuer:    DefaultIssuer,
		Algorithm: DefaultJWTAlgorithm,
		Expiry:    DefaultJWTExpiry,
	}
}

func WithSecretKey(secretKey string) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		c.SecretKey = secretKey
	}
}

func WithIssuer(issuer string) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		if strings.TrimSpace(issuer) == "" {
			issuer = DefaultIssuer
		}
		c.Issuer = issuer
	}
}

func WithAudience(audience ...string) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		c.Audience = append([]string(nil), audience...)
	}
}

func WithAlgorithm(algorithm string) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		if strings.TrimSpace(algorithm) == "" {
			algorithm = DefaultJWTAlgorithm
		}
		c.Algorithm = algorithm
	}
}

func WithExpiry(expiry time.Duration) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		if expiry == 0 {
			expiry = DefaultJWTExpiry
		}
		c.Expiry = expiry
	}
}

func WithJwtConfig(config JwtConfig) option.Option[JwtConfig] {
	return func(c *JwtConfig) {
		WithSecretKey(config.SecretKey)(c)
		WithIssuer(config.Issuer)(c)
		WithAudience(config.Audience...)(c)
		WithAlgorithm(config.Algorithm)(c)
		WithExpiry(config.Expiry)(c)
	}
}

func (c TokenConfig) jwtConfig() option.Option[JwtConfig] {
	return func(jwt *JwtConfig) {
		WithSecretKey(c.JWTSecretKey)(jwt)
		WithIssuer(c.JWTIssuer)(jwt)
		WithAudience(c.JWTAudience...)(jwt)
		WithAlgorithm(c.JWTAlgorithm)(jwt)
		WithExpiry(c.JWTExpiry)(jwt)
	}
}

type JwtManager[T any] struct {
	conf         *JwtConfig
	manager      *galatoken.JwtManager[T]
	legacyMethod *jwt.SigningMethodHMAC
	configErr    error
}

func NewJwtManager[T any](opts ...option.Option[JwtConfig]) *JwtManager[T] {
	conf := *NewJwtConfig(opts...)
	conf.SecretKey = strings.TrimSpace(conf.SecretKey)
	jm := &JwtManager[T]{conf: &conf}
	if conf.SecretKey == "" {
		jm.configErr = ErrEmptyJWTSecret
		return jm
	}
	method, err := jwtSigningMethod(conf.Algorithm)
	if err != nil {
		jm.configErr = err
		return jm
	}
	// Only pre-existing short-key configurations need the v0.1 jwtx path.
	// Choose once from the configuration, never retry a failed verification.
	if len(conf.SecretKey) < method.Hash.Size() {
		jm.legacyMethod = method
		return jm
	}
	jm.manager = galatoken.NewJwtManager[T](func(c *galatoken.JwtConfig) {
		c.SecretKey = conf.SecretKey
		c.Algorithm = method.Alg()
		// Authnly applies its issuer and audience rules after verification
		// for both paths, including its public error values.
		c.Issuer = ""
	})
	return jm
}

func (jm *JwtManager[T]) legacyKey(*jwt.Token) (any, error) {
	return []byte(jm.conf.SecretKey), nil
}

func (jm *JwtManager[T]) GenerateToken(userID string, data T) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", ErrEmptyUserID
	}
	if jm.configErr != nil {
		return "", jm.configErr
	}

	now := time.Now()
	claims := &Claims[T]{
		Data: data,
		RegisteredClaims: jwt.RegisteredClaims{
			ExpiresAt: jwt.NewNumericDate(now.Add(jm.conf.Expiry)),
			IssuedAt:  jwt.NewNumericDate(now),
			NotBefore: jwt.NewNumericDate(now),
			Issuer:    jm.conf.Issuer,
			Audience:  jwt.ClaimStrings(jm.conf.Audience),
			Subject:   userID,
			ID:        uuid.NewV4().String(),
		},
	}

	if jm.legacyMethod != nil {
		return jwtx.GenerateToken(jm.legacyKey,
			jwtx.WithClaims(func() jwt.Claims { return claims }),
			jwtx.WithSigningMethod(jm.legacyMethod))
	}
	return jm.manager.GenerateClaims(claims)
}

func (jm *JwtManager[T]) ParseToken(tokenStr string) (*Claims[T], error) {
	if strings.TrimSpace(tokenStr) == "" {
		return nil, ErrEmptyToken
	}
	if jm.configErr != nil {
		return nil, jm.configErr
	}

	claims := new(Claims[T])
	var err error
	if jm.legacyMethod != nil {
		_, err = jwtx.ParseToken(tokenStr, jm.legacyKey,
			jwtx.WithClaims(func() jwt.Claims { return claims }),
			jwtx.WithSigningMethod(jm.legacyMethod))
	} else {
		err = jm.manager.ParseClaims(tokenStr, claims)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to parse jwt token: %w", err)
	}
	if err := jm.validateRegisteredClaims(claims); err != nil {
		return nil, err
	}
	return claims, nil
}

func (jm *JwtManager[T]) validateRegisteredClaims(claims *Claims[T]) error {
	if claims == nil {
		return ErrInvalidToken
	}

	if issuer := strings.TrimSpace(jm.conf.Issuer); issuer != "" && claims.Issuer != issuer {
		return fmt.Errorf("%w: %s", ErrInvalidIssuer, claims.Issuer)
	}
	if len(jm.conf.Audience) > 0 && !audienceMatches(claims.Audience, jm.conf.Audience) {
		return fmt.Errorf("%w: %v", ErrInvalidAudience, claims.Audience)
	}
	return nil
}

func audienceMatches(actual jwt.ClaimStrings, expected []string) bool {
	for _, want := range expected {
		want = strings.TrimSpace(want)
		if want == "" {
			continue
		}
		for _, got := range actual {
			if got == want {
				return true
			}
		}
	}
	return false
}

func (jm *JwtManager[T]) VerifyToken(tokenStr string) (bool, error) {
	if _, err := jm.ParseToken(tokenStr); err != nil {
		return false, fmt.Errorf("failed to verify token: %w", err)
	}
	return true, nil
}

func GenerateJWTSecret(length int) string {
	return galatoken.GenerateJWTSecret(length)
}

func jwtSigningMethod(algorithm string) (*jwt.SigningMethodHMAC, error) {
	switch strings.ToUpper(strings.TrimSpace(algorithm)) {
	case "HS256":
		return jwt.SigningMethodHS256, nil
	case "HS384":
		return jwt.SigningMethodHS384, nil
	case "HS512":
		return jwt.SigningMethodHS512, nil
	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedJWTAlgorithm, algorithm)
	}
}
