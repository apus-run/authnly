package plugins_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/apus-run/authnly/core"
	authgin "github.com/apus-run/authnly/plugins/gin"
	authhttp "github.com/apus-run/authnly/plugins/http"
	"github.com/apus-run/authnly/storage/memory"
)

type readFailure struct{ core.Store }

func (readFailure) GetTokenState(context.Context, core.TokenValue) (*core.TokenState, bool, error) {
	return nil, false, errors.New("private database error")
}

func TestHTTPAndGinAuthentication(t *testing.T) {
	for _, adapter := range []string{"http", "gin"} {
		t.Run(adapter, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC()
			clock := core.Runtime{Now: func() time.Time { return now }}
			s := memory.NewStore(memory.WithRuntime(clock))
			m := core.NewManager(s, core.WithRuntime(clock))
			if _, err := m.Login(ctx, "alice", "expired"); err != nil {
				t.Fatal(err)
			}
			now = now.Add(m.Config().Timeout)
			if _, err := m.LoginWithRefresh(ctx, "alice", "access", "refresh", core.WithLoginType("staff")); err != nil {
				t.Fatal(err)
			}
			nonce, err := m.GenerateNonce(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = m.Login(ctx, "alice", "revoked"); err != nil {
				t.Fatal(err)
			}
			if err = m.Logout(ctx, "revoked"); err != nil {
				t.Fatal(err)
			}
			for _, tc := range []struct {
				header, cookie, query string
				accept                bool
			}{
				{"access", "", "", true}, {"", "access", "", true},
				{"", "", "access", false}, {"revoked", "access", "", false},
				{"expired", "access", "", false}, {"refresh", "access", "", false},
				{string(nonce), "access", "", false}, {"missing", "access", "", false},
				{"store-error", "", "", false},
			} {
				mgr := m
				if tc.header == "store-error" {
					mgr = core.NewManager(readFailure{s})
				}
				called := false
				next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					called = true
					auth, ok := core.AuthFromContext(r.Context())
					if !ok || auth.LoginID != "alice" || auth.LoginType != "staff" || auth.Kind != core.TokenKindAccess || auth.Token != "access" {
						t.Errorf("wrong identity: %+v", auth)
					}
					w.WriteHeader(http.StatusNoContent)
				})
				handler := authhttp.Middleware(mgr)(next)
				if adapter == "gin" {
					router := gin.New()
					router.GET("/", authgin.Middleware(mgr), gin.WrapH(next))
					handler = router
				}
				req := httptest.NewRequest(http.MethodGet, "/?token="+tc.query, nil)
				req.Header.Set(core.DefaultTokenName, tc.header)
				if tc.cookie != "" {
					req.AddCookie(&http.Cookie{Name: core.DefaultTokenName, Value: tc.cookie})
				}
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, req)
				want := http.StatusUnauthorized
				if tc.accept {
					want = http.StatusNoContent
				}
				if called != tc.accept || res.Code != want || strings.Contains(res.Body.String(), "private") {
					t.Errorf("%+v: status=%d called=%v body=%q", tc, res.Code, called, res.Body.String())
				}
			}
		})
	}
}
