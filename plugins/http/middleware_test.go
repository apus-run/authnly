package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"
	"github.com/apus-run/authnly/token"
	"github.com/apus-run/gala/components/authn"
)

func TestExtractorOrderAndBearerPrefix(t *testing.T) {
	extractor := NewExtractor(WithTokenName("bt"), WithTokenPrefix("Bearer"))

	req := httptest.NewRequest(http.MethodGet, "/?bt=query-token", nil)
	req.AddCookie(&http.Cookie{Name: "bt", Value: "cookie-token"})
	req.Header.Set("Authorization", "Bearer auth-token")
	req.Header.Set("bt", "header-token")
	got, ok := extractor.ExtractToken(req)
	if !ok || got != "header-token" {
		t.Fatalf("Header[TokenName] should win, got %q ok=%v", got, ok)
	}

	req.Header.Del("bt")
	got, ok = extractor.ExtractToken(req)
	if !ok || got != "auth-token" {
		t.Fatalf("Authorization should be second, got %q ok=%v", got, ok)
	}

	req.Header.Del("Authorization")
	got, ok = extractor.ExtractToken(req)
	if !ok || got != "cookie-token" {
		t.Fatalf("Cookie should be third, got %q ok=%v", got, ok)
	}

	// 默认顺序不含 query：token 出现在 URL 会泄漏到日志/历史/Referer。
	req = httptest.NewRequest(http.MethodGet, "/?bt=query-token", nil)
	if got, ok = extractor.ExtractToken(req); ok {
		t.Fatalf("Query must NOT be extracted by default, got %q", got)
	}

	// 显式 opt-in 后 query 作为最后来源生效。
	queryExtractor := NewExtractor(WithTokenName("bt"), WithTokenPrefix("Bearer"), WithQueryToken())
	req = httptest.NewRequest(http.MethodGet, "/?bt=query-token", nil)
	got, ok = queryExtractor.ExtractToken(req)
	if !ok || got != "query-token" {
		t.Fatalf("Query should be extracted when opted in, got %q ok=%v", got, ok)
	}
}

func TestMiddlewareInjectsAuthContext(t *testing.T) {
	manager := core.NewManager(memory.NewStore(), core.WithConfig(core.Config{
		TokenName:   "Authorization",
		TokenPrefix: "Bearer",
		Timeout:     time.Hour,
		Concurrent:  true,
		AutoRenew:   false,
	}))
	if _, err := manager.Login(context.Background(), "1001", "http-token"); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	handler := Middleware(manager)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loginID, err := core.RequireLoginID(r.Context())
		if err != nil {
			t.Fatalf("RequireLoginID failed: %v", err)
		}
		if loginID != "1001" {
			t.Fatalf("loginID = %q", loginID)
		}
		auth, _ := core.AuthFromContext(r.Context())
		if id, ok := authn.FromContext[*core.AuthContext](r.Context()); !ok || id != auth {
			t.Fatal("Authnly and Gala should share the authenticated identity")
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("Authorization", "Bearer http-token")
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusNoContent {
		t.Fatalf("status = %d", res.Code)
	}

	missing := httptest.NewRecorder()
	handler.ServeHTTP(missing, httptest.NewRequest(http.MethodGet, "/", nil))
	if missing.Code != http.StatusUnauthorized {
		t.Fatalf("missing token status = %d", missing.Code)
	}
}

func TestTokenGeneratorIntegrationWithHTTPMiddleware(t *testing.T) {
	manager := core.NewManager(memory.NewStore())
	generator := token.NewTokenGenerator[any](token.WithTokenStyle(token.TokenStyleSimple))
	tokenStr, err := generator.GenerateToken("1001", nil)
	if err != nil {
		t.Fatalf("GenerateToken failed: %v", err)
	}
	if _, err := manager.Login(context.Background(), "1001", core.TokenValue(tokenStr)); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	handler := Middleware(manager)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, err := core.RequireLoginID(r.Context()); err != nil {
			t.Fatalf("RequireLoginID failed: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set(core.DefaultTokenName, tokenStr)
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status = %d", res.Code)
	}
}

func TestMiddlewareAcceptsRefreshedAccessToken(t *testing.T) {
	store := memory.NewStore()
	manager := core.NewManager(store, core.WithConfig(core.Config{
		TokenName:   "Authorization",
		TokenPrefix: "Bearer",
		Timeout:     time.Hour,
		Concurrent:  true,
	}))
	if _, err := manager.LoginWithRefresh(context.Background(), "1001", "access-1", "refresh-1"); err != nil {
		t.Fatalf("LoginWithRefresh failed: %v", err)
	}
	if _, err := manager.Refresh(context.Background(), "refresh-1", "access-2", core.WithNextRefreshToken("refresh-2")); err != nil {
		t.Fatalf("Refresh failed: %v", err)
	}

	handler := Middleware(manager)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		loginID, err := core.RequireLoginID(r.Context())
		if err != nil {
			t.Fatalf("RequireLoginID failed: %v", err)
		}
		if loginID != "1001" {
			t.Fatalf("loginID = %q", loginID)
		}
		w.WriteHeader(http.StatusOK)
	}))

	oldReq := httptest.NewRequest(http.MethodGet, "/", nil)
	oldReq.Header.Set("Authorization", "Bearer access-1")
	oldRes := httptest.NewRecorder()
	handler.ServeHTTP(oldRes, oldReq)
	if oldRes.Code != http.StatusUnauthorized {
		t.Fatalf("old access token status = %d", oldRes.Code)
	}

	newReq := httptest.NewRequest(http.MethodGet, "/", nil)
	newReq.Header.Set("Authorization", "Bearer access-2")
	newRes := httptest.NewRecorder()
	handler.ServeHTTP(newRes, newReq)
	if newRes.Code != http.StatusOK {
		t.Fatalf("new access token status = %d", newRes.Code)
	}
}

func TestRevokedHeaderDoesNotFallBackToCookie(t *testing.T) {
	manager := core.NewManager(memory.NewStore())
	for _, value := range []core.TokenValue{"revoked", "active"} {
		if _, err := manager.Login(t.Context(), "1001", value); err != nil {
			t.Fatal(err)
		}
	}
	if err := manager.Logout(t.Context(), "revoked"); err != nil {
		t.Fatal(err)
	}
	handler := Middleware(manager)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.AddCookie(&http.Cookie{Name: core.DefaultTokenName, Value: "active"})
	req.Header.Set(core.DefaultTokenName, "revoked")
	for _, want := range []int{http.StatusUnauthorized, http.StatusNoContent} {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != want {
			t.Fatalf("status = %d, want %d", res.Code, want)
		}
		req.Header.Del(core.DefaultTokenName)
	}
}
