package token

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

func TestJwtManagerGenerateParseVerify(t *testing.T) {
	manager := NewJwtManager[map[string]string](
		WithSecretKey("test-secret"),
		WithIssuer("authnly-test"),
		WithAudience("app"),
		WithExpiry(time.Hour),
	)

	tokenStr, err := manager.GenerateToken("1001", map[string]string{"tenant": "acme"})
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	claims, err := manager.ParseToken(tokenStr)
	if err != nil {
		t.Fatalf("ParseToken failed: %v", err)
	}
	if claims.Subject != "1001" || claims.Data["tenant"] != "acme" {
		t.Fatalf("Unexpected claims: %#v", claims)
	}
	ok, err := manager.VerifyToken(tokenStr)
	if err != nil || !ok {
		t.Fatalf("VerifyToken ok=%v err=%v", ok, err)
	}
}

func TestJwtManagerRejectsIssuerAndAudienceMismatch(t *testing.T) {
	signer := NewJwtManager[string](
		WithSecretKey("test-secret"),
		WithIssuer("issuer-a"),
		WithAudience("app-a"),
		WithExpiry(time.Hour),
	)
	tokenStr, err := signer.GenerateToken("1001", "payload")
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}

	wrongIssuer := NewJwtManager[string](
		WithSecretKey("test-secret"),
		WithIssuer("issuer-b"),
		WithAudience("app-a"),
		WithExpiry(time.Hour),
	)
	if _, err := wrongIssuer.ParseToken(tokenStr); !errors.Is(err, ErrInvalidIssuer) {
		t.Fatalf("ParseToken with wrong issuer error = %v", err)
	}

	wrongAudience := NewJwtManager[string](
		WithSecretKey("test-secret"),
		WithIssuer("issuer-a"),
		WithAudience("app-b"),
		WithExpiry(time.Hour),
	)
	if _, err := wrongAudience.ParseToken(tokenStr); !errors.Is(err, ErrInvalidAudience) {
		t.Fatalf("ParseToken with wrong audience error = %v", err)
	}
}

func TestJwtManagerRequiresExplicitSecret(t *testing.T) {
	manager := NewJwtManager[string]()
	if _, err := manager.GenerateToken("1001", "payload"); !errors.Is(err, ErrEmptyJWTSecret) {
		t.Fatalf("GenerateToken without secret error = %v", err)
	}

	generator := NewTokenGenerator[string]()
	tokenStr, err := generator.GenerateToken("1001", "payload")
	if err != nil {
		t.Fatalf("Default TokenGenerator should use non-JWT token style: %v", err)
	}
	if tokenStr == "" {
		t.Fatal("Generated token should not be empty")
	}

	generator = NewTokenGenerator[string](WithTokenStyle(""))
	tokenStr, err = generator.GenerateToken("1001", "payload")
	if err != nil {
		t.Fatalf("Empty TokenStyle option should use non-JWT default: %v", err)
	}
	if tokenStr == "" {
		t.Fatal("Generated token should not be empty")
	}
}

func TestJwtManagerRejectsUnsupportedAlgorithm(t *testing.T) {
	manager := NewJwtManager[string](
		WithSecretKey("test-secret"),
		WithAlgorithm("RS256"),
	)
	if _, err := manager.GenerateToken("1001", "payload"); !errors.Is(err, ErrUnsupportedJWTAlgorithm) {
		t.Fatalf("GenerateToken with unsupported algorithm error = %v", err)
	}
}

func TestNilOptionsAreIgnored(t *testing.T) {
	var jwtOpt func(*JwtConfig)
	var tokenOpt func(*TokenConfig)

	manager := NewJwtManager[string](jwtOpt, WithSecretKey("test-secret"))
	if _, err := manager.GenerateToken("1001", "payload"); err != nil {
		t.Fatalf("GenerateToken with nil option failed: %v", err)
	}

	generator := NewTokenGenerator[string](tokenOpt)
	tokenStr, err := generator.GenerateToken("1001", "payload")
	if err != nil {
		t.Fatalf("GenerateToken with nil option failed: %v", err)
	}
	if tokenStr == "" {
		t.Fatal("Generated token should not be empty")
	}
}

func TestTokenGeneratorStyles(t *testing.T) {
	styles := []TokenStyle{
		TokenStyleSimple,
		TokenStyleTimestamp,
		TokenStyleUUID,
		TokenStyleHash,
		TokenStyleJWT,
		TokenStyleTiktok,
	}

	for _, style := range styles {
		t.Run(string(style), func(t *testing.T) {
			generator := NewTokenGenerator[string](
				WithTokenStyle(style),
				WithJWTSecretKey("test-secret"),
				WithJWTIssuer("authnly-test"),
			)
			tokenStr, err := generator.GenerateToken("1001", "payload")
			if err != nil {
				t.Fatalf("GenerateToken failed: %v", err)
			}
			if tokenStr == "" {
				t.Fatal("Generated token should not be empty")
			}
		})
	}
}

func TestJWTCompatibility(t *testing.T) {
	for _, method := range []*jwt.SigningMethodHMAC{jwt.SigningMethodHS256, jwt.SigningMethodHS384, jwt.SigningMethodHS512} {
		t.Run(method.Alg(), func(t *testing.T) {
			secret := strings.Repeat("k", method.Hash.Size())
			manager := NewJwtManager[string](WithSecretKey(secret), WithAlgorithm(method.Alg()), WithAudience("app", "admin"))
			// v0.1.1 stored the payload in data and used hurry-app as the default issuer.
			claims := jwt.MapClaims{
				"sub": "1001", "iss": "hurry-app", "aud": "admin", "data": "payload",
				"exp": time.Now().Add(time.Hour).Unix(),
			}
			sign := func() string {
				t.Helper()
				raw, err := jwt.NewWithClaims(method, claims).SignedString([]byte(secret))
				if err != nil {
					t.Fatal(err)
				}
				return raw
			}
			got, err := manager.ParseToken(sign())
			if err != nil || got.Subject != "1001" || got.Data != "payload" {
				t.Fatalf("parse v0.1.1 claims = %+v, err = %v", got, err)
			}
			claims["iss"] = "other"
			if _, err := manager.ParseToken(sign()); !errors.Is(err, ErrInvalidIssuer) {
				t.Fatalf("wrong issuer error = %v", err)
			}
			claims["iss"], claims["aud"] = "hurry-app", "other"
			if _, err := manager.ParseToken(sign()); !errors.Is(err, ErrInvalidAudience) {
				t.Fatalf("wrong audience error = %v", err)
			}
			claims["aud"], claims["exp"] = "app", time.Now().Add(-time.Hour).Unix()
			if _, err := manager.ParseToken(sign()); !errors.Is(err, jwt.ErrTokenExpired) {
				t.Fatalf("expired token error = %v", err)
			}

			generator := NewTokenGenerator[string](WithTokenStyle(TokenStyleJWT),
				WithJWTSecretKey(secret), WithJWTAlgorithm(method.Alg()), WithJWTAudience("app"))
			raw, err := generator.GenerateToken("1001", "payload")
			if err != nil {
				t.Fatal(err)
			}
			var issued Claims[string]
			_, err = jwt.ParseWithClaims(raw, &issued, func(*jwt.Token) (any, error) {
				return []byte(secret), nil
			}, jwt.WithValidMethods([]string{method.Alg()}), jwt.WithIssuer("hurry-app"), jwt.WithAudience("app"))
			if err != nil || issued.Subject != "1001" || issued.Data != "payload" || issued.ID == "" || issued.ExpiresAt == nil {
				t.Fatalf("issued claims = %+v, err = %v", issued, err)
			}
		})
	}
}

func TestJWTRejectsWrongKeyAndAlgorithm(t *testing.T) {
	for _, tc := range []struct{ name, secret string }{
		{"legacy", "test-secret"},
		{"standard", strings.Repeat("k", 64)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			signer := NewJwtManager[string](WithSecretKey(tc.secret), WithAlgorithm("HS512"))
			raw, err := signer.GenerateToken("1001", "payload")
			if err != nil {
				t.Fatal(err)
			}
			wrongKey := NewJwtManager[string](WithSecretKey(tc.secret+"x"), WithAlgorithm("HS512"))
			wrongAlg := NewJwtManager[string](WithSecretKey(tc.secret), WithAlgorithm("HS256"))
			for name, verifier := range map[string]*JwtManager[string]{"key": wrongKey, "algorithm": wrongAlg} {
				if ok, err := verifier.VerifyToken(raw); ok || err == nil {
					t.Errorf("accepted token with wrong %s", name)
				}
			}
		})
	}
}

func TestTokenGeneratorCompatibility(t *testing.T) {
	simple, err := NewTokenGenerator[any](WithSimpleTokenLength(23)).GenerateToken("", nil)
	if err != nil || len(simple) != 23 {
		t.Fatalf("simple length = %d, err = %v", len(simple), err)
	}
	id, err := NewTokenGenerator[any](WithTokenStyle(TokenStyleUUID)).GenerateToken("", nil)
	if err != nil || len(id) != 36 || id[14] != '4' {
		t.Fatalf("expected UUIDv4, got %q, err = %v", id, err)
	}
	_, err = NewTokenGenerator[any](WithTokenStyle("unknown")).GenerateToken("", nil)
	if !errors.Is(err, ErrUnsupportedTokenStyle) {
		t.Fatalf("unsupported style error = %v", err)
	}
}

// Captured from v0.1.1 (acf20b1), not minted by the implementation under
// test. The fixture used the synctest epoch and a 36500-day test lifetime.
func TestV011ShortKeyJWT(t *testing.T) {
	const raw = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJkYXRhIjp7InRlbmFudCI6ImFjbWUifSwiaXNzIjoiaHVycnktYXBwIiwic3ViIjoiYWxpY2UiLCJleHAiOjQxMDAyODQ4MDAsIm5iZiI6OTQ2Njg0ODAwLCJpYXQiOjk0NjY4NDgwMCwianRpIjoiYmEwMTkyYTktZTY2Ny00YTkyLWExNmYtYzc1YjJkNWQwYzVkIn0.Tu9dbIwxz9H3Suvo7ZLhyxu2F9zJjz0xLZg0gCfDKZQ"
	m := NewJwtManager[map[string]string](WithSecretKey("compat-only"))
	claims, err := m.ParseToken(raw)
	if err != nil || claims.Subject != "alice" || claims.Issuer != "hurry-app" || claims.Data["tenant"] != "acme" {
		t.Fatalf("v0.1.1: %+v, %v", claims, err)
	}
	other := NewJwtManager[map[string]string](WithSecretKey("other-test-key"))
	if _, err = other.ParseToken(raw); err == nil {
		t.Fatal("accepted fixture with wrong key")
	}
}
