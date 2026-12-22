package core

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/apus-run/authnly/pkg/option"
)

type Manager struct {
	config      Config
	store       Store
	atomicStore AtomicStore
	authorizer  Authorizer
	eventBus    EventBus
	runtime     Runtime
}

func NewManager(store Store, opts ...Option) *Manager {
	if store == nil {
		panic("core: nil store")
	}

	m := &Manager{
		config:     DefaultConfig(),
		store:      store,
		authorizer: NoopAuthorizer{},
		eventBus:   NewEventBus(),
		runtime:    DefaultRuntime(),
	}
	option.Apply(m, opts...)
	m.atomicStore, _ = m.store.(AtomicStore)
	m.config.Refresh = m.config.Refresh.withDefaults()
	m.config.Nonce = m.config.Nonce.withDefaults()
	return m
}

func (m *Manager) Config() Config {
	return m.config
}

func (m *Manager) Login(ctx context.Context, loginID string, token TokenValue, opts ...LoginOption) (*TokenState, error) {
	ctx = normalizeContext(ctx)
	loginOpts := loginOptions{loginType: DefaultLoginType}
	option.Apply(&loginOpts, opts...)
	state, err := m.prepareLogin(ctx, loginID, token, loginOpts)
	if err != nil {
		return nil, err
	}
	if m.config.Concurrent {
		err = m.store.SaveTokenState(ctx, state, max(m.config.Timeout, 0))
	} else {
		// A failed replacement needs the same persisted identity as a pair.
		pending, stageErr := m.stage(ctx, state)
		if stageErr != nil {
			return nil, stageErr
		}
		err = m.updateTokenState(ctx, pending, state, m.remainingTTL(m.now(), state))
	}
	if err != nil {
		return nil, err
	}
	if err := m.finishLogin(ctx, state, token); err != nil {
		return nil, err
	}
	return withPlaintextToken(state.Clone(), token), nil
}

func (m *Manager) prepareLogin(ctx context.Context, loginID string, token TokenValue, loginOpts loginOptions) (*TokenState, error) {
	loginID = strings.TrimSpace(loginID)
	if loginID == "" {
		return nil, ErrEmptyLoginID
	}
	token = TokenValue(strings.TrimSpace(string(token)))
	if token == "" {
		return nil, ErrEmptyToken
	}

	if !loginOpts.fromRefresh && m.config.RequireNonce {
		if loginOpts.nonce == "" {
			return nil, ErrEmptyNonce
		}
		if _, err := m.ConsumeNonce(ctx, loginOpts.nonce); err != nil {
			return nil, err
		}
	}

	now := m.now()
	subject := LoginSubject{LoginID: loginID, LoginType: loginOpts.loginType}.Normalize()
	// Prepare the session before replacing or issuing credentials. A failed
	// session write must never require an unconditional token deletion.
	ttl := max(m.config.Timeout, 0)
	if err := m.syncSessionTTL(ctx, subject, ttl); err != nil {
		return nil, err
	}

	created := now
	if !m.config.Concurrent {
		// Order a replacement after all observed logins even on a frozen clock.
		// Expiry still uses wall time. Never delete a winner before inserting.
		prior, err := m.store.FindTokenStates(ctx, subject, TokenKindAccess)
		if err != nil {
			return nil, err
		}
		for _, old := range prior {
			if !created.After(old.CreatedAt) {
				created = old.CreatedAt.Add(time.Nanosecond)
			}
		}
	}

	var expiresAt *time.Time
	if ttl > 0 {
		exp := now.Add(ttl).UTC()
		expiresAt = &exp
	}
	return &TokenState{
		Token:        storeKey(token),
		Kind:         TokenKindAccess,
		LoginID:      subject.LoginID,
		LoginType:    subject.LoginType,
		Device:       loginOpts.device,
		CreatedAt:    created,
		LastActiveAt: now,
		ExpiresAt:    expiresAt,
		Status:       TokenStatusActive,
		Metadata:     cloneRawMessage(loginOpts.metadata),
	}, nil
}

func (m *Manager) finishLogin(ctx context.Context, state *TokenState, token TokenValue) error {
	if !m.config.Concurrent {
		replaced, err := m.reconcileAccess(ctx, state.Subject())
		if replaced {
			m.publish(ctx, Event{Type: EventReplaced, LoginID: state.LoginID, LoginType: state.LoginType})
		}
		if err != nil {
			return m.rollbackIssued(ctx, state, err)
		}
	}
	m.publish(ctx, Event{Type: EventLogin, LoginID: state.LoginID, LoginType: state.LoginType, Token: TokenValue(strings.TrimSpace(string(token)))})
	return nil
}

// With distinct fresh keys only a greater login can displace a smaller one.
// The last writer sees all surviving keys. Concurrent ties use the stored key.
func (m *Manager) reconcileAccess(ctx context.Context, subject LoginSubject) (bool, error) {
	states, err := m.store.FindTokenStates(ctx, subject, TokenKindAccess, TokenKindRefresh)
	if err != nil {
		return false, err
	}
	// The access is always staged before its refresh. Leave pending pairs
	// alone: each successful activation runs its own reconciliation.
	var winner *TokenState
	keep := make(map[TokenValue]bool)
	now := m.now()
	for _, s := range states {
		if s.Kind == TokenKindRefresh {
			continue
		}
		if s.IsConsumed() {
			keep[s.Token] = true
		}
		if s.IsActive(now) && (winner == nil || s.CreatedAt.After(winner.CreatedAt) || s.CreatedAt.Equal(winner.CreatedAt) && s.Token > winner.Token) {
			winner = s
		}
	}
	if winner == nil {
		return false, nil
	}
	keep[winner.Token] = true
	if m.config.Refresh.RevokeRefreshOnLogout {
		for _, s := range states {
			if s.Kind != TokenKindRefresh || (s.Refresh != nil && keep[s.Refresh.AccessToken]) {
				continue
			}
			if err := m.removeReplacedRefresh(ctx, s); err != nil {
				return false, err
			}
		}
	}
	replaced := false
	for _, s := range states {
		if s.Kind != TokenKindRefresh && s.IsActive(now) && s.Token != winner.Token {
			if err := m.store.DeleteTokenState(ctx, s.Token); err != nil {
				return replaced, err
			}
			replaced = true
		}
	}
	return replaced, nil
}

// A reusable refresh can change its access link after enumeration. Revoke
// the observed snapshot before deleting the key, never a newer live link.
func (m *Manager) removeReplacedRefresh(ctx context.Context, state *TokenState) error {
	if m.atomicStore != nil && !state.IsRevoked() {
		revoked := state.Clone()
		revoked.MarkRevoked(m.now())
		ok, err := m.tryUpdateTokenState(ctx, state, revoked, m.remainingTTL(m.now(), state))
		if err != nil {
			return err
		}
		if !ok {
			current, found, err := m.store.GetTokenState(ctx, state.Token)
			if err != nil || !found || current == nil || current.IsRevoked() {
				return err
			}
			return ErrTokenInvalid
		}
	}
	return m.store.DeleteTokenState(ctx, state.Token)
}

func (m *Manager) GetTokenState(ctx context.Context, token TokenValue) (*TokenState, error) {
	state, err := m.getTokenState(ctx, token, true)
	if err != nil {
		return nil, err
	}
	return withPlaintextToken(state, token), nil
}

func (m *Manager) getTokenState(ctx context.Context, token TokenValue, allowAutoRenew bool) (*TokenState, error) {
	state, err := m.readTokenState(ctx, token, allowAutoRenew)
	if err != nil {
		return nil, err
	}
	return state.Clone(), nil
}

// Authenticate checks an access credential and detaches only the fields
// exposed to the caller. The Store never receives a plaintext token.
func Authenticate(ctx context.Context, m *Manager, token TokenValue) (*AuthContext, error) {
	if m == nil {
		return nil, ErrNotLogin
	}
	state, err := m.readTokenState(ctx, token, true)
	if err != nil {
		return nil, err
	}
	if state.Kind != TokenKindAccess {
		return nil, ErrTokenInvalid
	}
	state.Token = TokenValue(strings.TrimSpace(string(token)))
	return NewAuthContext(&state), nil
}

// The returned value borrows nested fields. Only mutate top-level fields
// here, and copy mutable data before writing to the Store or returning it.
func (m *Manager) readTokenState(ctx context.Context, token TokenValue, allowAutoRenew bool) (TokenState, error) {
	ctx = normalizeContext(ctx)
	key := storeKey(token)
	if key == "" {
		return TokenState{}, ErrEmptyToken
	}

	stored, ok, err := m.store.GetTokenState(ctx, key)
	if err != nil {
		return TokenState{}, err
	}
	if !ok || stored == nil {
		return TokenState{}, ErrTokenNotFound
	}
	state := *stored
	state.Normalize()

	if state.Status != TokenStatusActive {
		return TokenState{}, ErrTokenInvalid
	}

	now := m.now()
	if state.IsExpired(now) {
		_ = m.store.DeleteTokenState(ctx, key)
		return TokenState{}, ErrTokenNotFound
	}

	if allowAutoRenew && m.config.AutoRenew && state.Kind == TokenKindAccess {
		state.Touch(now)
		if m.config.ActiveTimeout > 0 {
			expiresAt := now.Add(m.config.ActiveTimeout).UTC()
			state.ExpiresAt = &expiresAt
		}
		ttl := m.remainingTTL(now, &state)
		// The write can invalidate the Store's previous loan.
		next := state.Clone()
		updated, err := m.tryUpdateTokenState(ctx, stored, next, ttl)
		if err != nil {
			return TokenState{}, err
		}
		if !updated {
			// A concurrent renew may have won. Revalidate once without writing
			// again, and never follow the key to a different login.
			current, err := m.readTokenState(ctx, token, false)
			if errors.Is(err, ErrTokenNotFound) {
				return TokenState{}, ErrTokenInvalid
			}
			if err != nil {
				return TokenState{}, err
			}
			if current.Kind != TokenKindAccess || current.Subject() != state.Subject() || !current.CreatedAt.Equal(state.CreatedAt) {
				return TokenState{}, ErrTokenInvalid
			}
			return current, nil
		}
		if err := m.syncSessionTTL(ctx, state.Subject(), ttl); err != nil {
			return TokenState{}, err
		}
		// A listener can write the same key and invalidate the retained snapshot.
		next = next.Clone()
		m.publishTokenEvent(ctx, EventRenewTimeout, next)
		return *next, nil
	}

	return state, nil
}

func (m *Manager) IsValid(ctx context.Context, token TokenValue) bool {
	_, err := m.readTokenState(ctx, token, true)
	return err == nil
}

func (m *Manager) Renew(ctx context.Context, token TokenValue, ttl time.Duration) error {
	ctx = normalizeContext(ctx)
	state, err := m.getTokenState(ctx, token, false)
	if err != nil {
		return err
	}
	// A blind save could turn a concurrently consumed nonce back into an active one.
	if state.Kind == TokenKindNonce && m.atomicStore == nil {
		return ErrUnsupportedKind
	}

	expected := state.Clone()
	now := m.now()
	state.Touch(now)
	if ttl > 0 {
		expiresAt := now.Add(ttl).UTC()
		state.ExpiresAt = &expiresAt
	} else {
		state.ExpiresAt = nil
	}
	if err := m.updateTokenState(ctx, expected, state, ttl); err != nil {
		return err
	}
	if err := m.syncSessionTTL(ctx, state.Subject(), ttl); err != nil {
		return err
	}
	m.publishTokenEvent(ctx, EventRenewTimeout, state)
	return nil
}

func (m *Manager) syncSessionTTL(ctx context.Context, subject LoginSubject, ttl time.Duration) error {
	subject = subject.Normalize()
	if m.atomicStore != nil {
		return m.atomicStore.EnsureSession(ctx, subject, ttl)
	}
	session, ok, err := m.store.GetSession(ctx, subject)
	if err != nil {
		return err
	}
	if !ok {
		session = NewSessionForSubject(subject)
	}
	return m.store.SaveSession(ctx, session, ttl)
}

func (m *Manager) Logout(ctx context.Context, token TokenValue) error {
	ctx = normalizeContext(ctx)
	state, err := m.getTokenState(ctx, token, false)
	if err != nil {
		return err
	}
	// state.Token 已是存储键（哈希），直接按它删除，无需再对明文求键。
	if err := m.store.DeleteTokenState(ctx, state.Token); err != nil {
		return err
	}
	if err := m.revokeRefreshForAccessToken(ctx, state); err != nil {
		return err
	}
	m.publish(ctx, Event{
		Type:      EventLogout,
		LoginID:   state.LoginID,
		LoginType: state.LoginType,
		Token:     token,
	})
	return nil
}

func (m *Manager) LogoutByLoginID(ctx context.Context, loginID string, opts ...LogoutOption) error {
	ctx = normalizeContext(ctx)
	loginID = strings.TrimSpace(loginID)
	if loginID == "" {
		return ErrEmptyLoginID
	}

	logoutOpts := logoutOptions{loginType: DefaultLoginType}
	option.Apply(&logoutOpts, opts...)

	subject := LoginSubject{LoginID: loginID, LoginType: logoutOpts.loginType}.Normalize()
	// Stop new refresh commits before deleting the access tokens they issued.
	if m.config.Refresh.RevokeRefreshOnLogout {
		if err := m.revokeRefreshForSubject(ctx, subject); err != nil {
			return err
		}
	}
	if err := m.store.DeleteTokenStates(ctx, subject, TokenKindAccess); err != nil {
		return err
	}
	if logoutOpts.deleteSession {
		if err := m.store.DeleteSession(ctx, subject); err != nil {
			return err
		}
	}
	m.publish(ctx, Event{
		Type:      EventKickOut,
		LoginID:   subject.LoginID,
		LoginType: subject.LoginType,
	})
	return nil
}

// revokeRefreshForAccessToken 删除与给定 access token 关联的 refresh token 状态。
func (m *Manager) revokeRefreshForAccessToken(ctx context.Context, state *TokenState) error {
	if !m.config.Refresh.RevokeRefreshOnLogout || state == nil || state.Token == "" {
		return nil
	}
	states, err := m.store.FindTokenStates(ctx, state.Subject(), TokenKindRefresh)
	if err != nil {
		return err
	}
	for _, rs := range states {
		if rs == nil || rs.Refresh == nil || rs.Refresh.AccessToken != state.Token {
			continue
		}
		if err := m.store.DeleteTokenState(ctx, rs.Token); err != nil {
			return err
		}
	}
	return nil
}

// revokeRefreshForSubject 删除某登录主体下的全部 refresh token 状态。
func (m *Manager) revokeRefreshForSubject(ctx context.Context, subject LoginSubject) error {
	// A store may enumerate keys before deleting them. A concurrent rotation
	// can publish its successor between enumeration and removal of the claim.
	for range 32 {
		if err := m.store.DeleteTokenStates(ctx, subject, TokenKindRefresh); err != nil {
			return err
		}
		remaining, err := m.store.FindTokenStates(ctx, subject, TokenKindRefresh)
		if err != nil || len(remaining) == 0 {
			return err
		}
	}
	return ErrTokenInvalid
}

func (m *Manager) GetSession(ctx context.Context, loginID string, opts ...SessionOption) (*Session, error) {
	ctx = normalizeContext(ctx)
	loginID = strings.TrimSpace(loginID)
	if loginID == "" {
		return nil, ErrEmptySessionID
	}
	subject := sessionSubject(loginID, opts)
	session, ok, err := m.store.GetSession(ctx, subject)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrSessionNotFound
	}
	return session.Clone(), nil
}

func (m *Manager) SaveSession(ctx context.Context, session *Session) error {
	ctx = normalizeContext(ctx)
	if session == nil {
		return ErrEmptySessionID
	}
	session = session.Clone()
	session.Subject = session.Subject.Normalize()
	if session.Subject.IsZero() {
		return ErrEmptySessionID
	}
	if session.Data == nil {
		session.Data = make(map[string]any)
	}
	return m.store.SaveSession(ctx, session, m.config.Timeout)
}

func (m *Manager) DeleteSession(ctx context.Context, loginID string, opts ...SessionOption) error {
	ctx = normalizeContext(ctx)
	loginID = strings.TrimSpace(loginID)
	if loginID == "" {
		return ErrEmptySessionID
	}
	return m.store.DeleteSession(ctx, sessionSubject(loginID, opts))
}

func sessionSubject(loginID string, opts []SessionOption) LoginSubject {
	sessionOpts := sessionOptions{loginType: DefaultLoginType}
	option.Apply(&sessionOpts, opts...)
	return LoginSubject{LoginID: loginID, LoginType: sessionOpts.loginType}.Normalize()
}

func (m *Manager) CheckAuthority(ctx context.Context, authority Authority) error {
	ctx = normalizeContext(ctx)
	auth, err := RequireAuth(ctx)
	if err != nil {
		return err
	}
	authority.Value = strings.TrimSpace(authority.Value)
	if authority.Value == "" {
		return ErrEmptyAuthority
	}
	ok, err := m.authorizer.HasAuthority(ctx, auth.LoginID, authority)
	if err != nil {
		return err
	}
	if !ok {
		return AuthorityDeniedError{Authority: authority}
	}
	return nil
}

func (m *Manager) CheckPermission(ctx context.Context, permission string) error {
	return m.CheckAuthority(ctx, Permission(permission))
}

func (m *Manager) CheckRole(ctx context.Context, role string) error {
	return m.CheckAuthority(ctx, Role(role))
}

func (m *Manager) CheckAll(ctx context.Context, authorities ...Authority) error {
	for _, authority := range authorities {
		if err := m.CheckAuthority(ctx, authority); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) CheckAny(ctx context.Context, authorities ...Authority) error {
	var denied error
	for _, authority := range authorities {
		err := m.CheckAuthority(ctx, authority)
		if err == nil {
			return nil
		}
		if errors.Is(err, ErrAuthorityDenied) {
			denied = err
			continue
		}
		return err
	}
	if denied != nil {
		return denied
	}
	return ErrAuthorityDenied
}

func (m *Manager) now() time.Time {
	return m.runtime.Now().UTC()
}

// Only for events carrying the stored key, before plaintext is attached.
func (m *Manager) publishTokenEvent(ctx context.Context, typ EventType, state *TokenState) {
	m.publish(ctx, Event{
		Type:      typ,
		LoginID:   state.LoginID,
		LoginType: state.LoginType,
		Token:     state.Token,
	})
}

func (m *Manager) publish(ctx context.Context, event Event) {
	if m.eventBus == nil {
		return
	}
	if event.Time.IsZero() {
		event.Time = m.now()
	}
	m.eventBus.Publish(ctx, event)
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func ctxErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

func (m *Manager) updateTokenState(ctx context.Context, expected, next *TokenState, ttl time.Duration) error {
	updated, err := m.tryUpdateTokenState(ctx, expected, next, ttl)
	if err == nil && !updated {
		return ErrTokenInvalid
	}
	return err
}

func (m *Manager) tryUpdateTokenState(ctx context.Context, expected, next *TokenState, ttl time.Duration) (bool, error) {
	if m.atomicStore != nil {
		updated, err := m.atomicStore.CompareAndSwapTokenState(ctx, expected, next, ttl)
		if err != nil || updated || (expected.Kind != "" && expected.Status != "" && expected.LoginType != "") {
			return updated, err
		}
		// A wrapper may omit defaults on Get but forward CAS to an expanded store.
		normalized := *expected
		normalized.Normalize()
		return m.atomicStore.CompareAndSwapTokenState(ctx, &normalized, next, ttl)
	}
	// Legacy stores can detect a previously revoked claim. Only AtomicStore
	// closes the race between this read and the following write.
	if expected.IsConsumed() || expected.Kind == TokenKindRefresh {
		current, found, err := m.store.GetTokenState(ctx, expected.Token)
		if err != nil || !found || !reflect.DeepEqual(current, expected) {
			return false, err
		}
	}
	err := m.store.SaveTokenState(ctx, next, ttl)
	return err == nil, err
}

func (m *Manager) consumeTokenState(ctx context.Context, token TokenValue, kind TokenKind) (*TokenState, bool, error) {
	if m.atomicStore != nil {
		return m.atomicStore.ConsumeTokenStateOfKind(ctx, token, kind)
	}
	// Legacy stores retain their API. Preflight avoids wrong-kind side effects in
	// sequential calls; only the optional capability closes concurrent rebinding.
	state, found, err := m.store.GetTokenState(ctx, token)
	if err != nil || !found || state == nil {
		return state, found, err
	}
	check := *state
	check.Normalize()
	if check.Kind != kind || !check.IsActive(m.now()) {
		return &check, true, nil
	}
	return m.store.ConsumeTokenState(ctx, token)
}

// storeKey 把明文 token 派生为存储键（十六进制 SHA-256）。
//
// token 是高熵不透明凭证，无需加盐即可抵御彩虹表；以哈希作为 Store 的物理键、
// 且不把明文写入持久化值，确保数据库/Redis 被拖库或备份泄露时也无法还原 token。
// 哈希是单向的，不影响按 token 查找：Manager 在每个接收明文 token 的入口处统一
// 派生存储键，Store 始终只见哈希、从不接触明文。
//
// 注意：该转换是本库的存储边界约定——TokenState.Token 在库内部恒为存储键（哈希），
// 明文仅作为局部变量存在，只在把独立快照交还外部调用方时注入。
func storeKey(token TokenValue) TokenValue {
	trimmed := strings.TrimSpace(string(token))
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	var encoded [sha256.Size * 2]byte
	hex.Encode(encoded[:], sum[:])
	return TokenValue(string(encoded[:]))
}

// withPlaintextToken 只接收独立快照。注入明文后禁止将其写回 Store。
func withPlaintextToken(state *TokenState, plaintext TokenValue) *TokenState {
	state.Token = TokenValue(strings.TrimSpace(string(plaintext)))
	return state
}
