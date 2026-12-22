package grpc_test

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"

	authngrpc "github.com/apus-run/authnly/plugins/grpc"
)

// authHealthServer 在标准 Health 服务里断言 AuthContext 已注入。
type authHealthServer struct {
	healthpb.UnimplementedHealthServer
	t *testing.T
}

func (s *authHealthServer) Check(ctx context.Context, _ *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	loginID, err := core.RequireLoginID(ctx)
	if err != nil {
		s.t.Errorf("RequireLoginID failed: %v", err)
		return nil, err
	}
	if loginID != "1001" {
		s.t.Errorf("loginID = %q", loginID)
	}
	return &healthpb.HealthCheckResponse{Status: healthpb.HealthCheckResponse_SERVING}, nil
}

func dial(t *testing.T, manager *core.Manager, clientOpts ...authngrpc.ClientOption) (healthpb.HealthClient, func()) {
	t.Helper()
	lis := bufconn.Listen(1024 * 1024)
	srv := grpc.NewServer(grpc.UnaryInterceptor(authngrpc.UnaryServerInterceptor(manager)))
	healthpb.RegisterHealthServer(srv, &authHealthServer{t: t})
	go func() { _ = srv.Serve(lis) }()

	dialOpts := []grpc.DialOption{
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	}
	if len(clientOpts) > 0 {
		dialOpts = append(dialOpts, grpc.WithUnaryInterceptor(authngrpc.UnaryClientInterceptor(clientOpts...)))
	}
	conn, err := grpc.NewClient("passthrough:///bufnet", dialOpts...)
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	return healthpb.NewHealthClient(conn), func() {
		_ = conn.Close()
		srv.Stop()
	}
}

func TestUnaryServerInterceptorAcceptsValidToken(t *testing.T) {
	manager := core.NewManager(memory.NewStore())
	if _, err := manager.Login(context.Background(), "1001", "access-1"); err != nil {
		t.Fatalf("Login failed: %v", err)
	}

	client, cleanup := dial(t, manager, authngrpc.WithTokenSource(func(context.Context) (core.TokenValue, bool) {
		return "access-1", true
	}))
	defer cleanup()

	if _, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{}); err != nil {
		t.Fatalf("Check with valid token failed: %v", err)
	}
}

func TestUnaryServerInterceptorRejectsMissingToken(t *testing.T) {
	manager := core.NewManager(memory.NewStore())
	client, cleanup := dial(t, manager)
	defer cleanup()

	_, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("missing token code = %v, want Unauthenticated", status.Code(err))
	}
}

func TestUnaryServerInterceptorRejectsInvalidToken(t *testing.T) {
	manager := core.NewManager(memory.NewStore())
	client, cleanup := dial(t, manager, authngrpc.WithTokenSource(func(context.Context) (core.TokenValue, bool) {
		return "bogus", true
	}))
	defer cleanup()

	_, err := client.Check(context.Background(), &healthpb.HealthCheckRequest{})
	if status.Code(err) != codes.Unauthenticated {
		t.Fatalf("invalid token code = %v, want Unauthenticated", status.Code(err))
	}
}

type authStore struct {
	core.Store
	state *core.TokenState
	err   error
}

func (s authStore) GetTokenState(context.Context, core.TokenValue) (*core.TokenState, bool, error) {
	return s.state.Clone(), s.state != nil, s.err
}

type incomingStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s incomingStream) Context() context.Context { return s.ctx }

func TestUnaryAndStreamAuthentication(t *testing.T) {
	ctx := metadata.NewIncomingContext(t.Context(), metadata.Pairs("authorization", "access"))
	now := time.Now().UTC()
	for _, tc := range []struct {
		name   string
		kind   core.TokenKind
		expiry *time.Time
	}{
		{"valid", core.TokenKindAccess, nil},
		{"expired", core.TokenKindAccess, &now},
		{"zero", core.TokenKindAccess, &time.Time{}},
		{"refresh", core.TokenKindRefresh, nil},
		{"nonce", core.TokenKindNonce, nil},
		{"revoked", core.TokenKindAccess, nil},
		{"store-error", core.TokenKindAccess, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := authStore{Store: memory.NewStore(), state: &core.TokenState{
				LoginID: "alice", LoginType: "staff", Kind: tc.kind,
				Status: core.TokenStatusActive, ExpiresAt: tc.expiry,
			}}
			if tc.name == "revoked" {
				store.state.Status = core.TokenStatusRevoked
			}
			if tc.name == "store-error" {
				store.state = nil
				store.err = errors.New("private database error")
			}
			m := core.NewManager(store, core.WithRuntime(core.Runtime{Now: func() time.Time { return now }}))
			for _, stream := range []bool{false, true} {
				called := false
				check := func(ctx context.Context) {
					called = true
					auth, ok := core.AuthFromContext(ctx)
					if !ok || auth.LoginID != "alice" || auth.LoginType != "staff" || auth.Token != "access" || auth.Kind != core.TokenKindAccess {
						t.Errorf("wrong identity: %+v", auth)
					}
				}
				var err error
				if stream {
					err = authngrpc.StreamServerInterceptor(m)(nil, incomingStream{ctx: ctx}, nil, func(_ any, ss grpc.ServerStream) error {
						check(ss.Context())
						return nil
					})
				} else {
					_, err = authngrpc.UnaryServerInterceptor(m)(ctx, nil, nil, func(ctx context.Context, _ any) (any, error) {
						check(ctx)
						return nil, nil
					})
				}
				want := codes.Unauthenticated
				if tc.name == "valid" {
					want = codes.OK
				}
				if called != (want == codes.OK) || status.Code(err) != want || strings.Contains(status.Convert(err).Message(), "private") {
					t.Errorf("stream=%v called=%v err=%v", stream, called, err)
				}
			}
		})
	}
}
