package core

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/apus-run/authnly/pkg/option"
)

const DefaultRefreshTimeout = 7 * 24 * time.Hour

type RefreshConfig struct {
	Timeout                    time.Duration
	RotateRefreshToken         bool
	RevokeAccessTokenOnRefresh bool
	RevokeRefreshOnLogout      bool
}

func DefaultRefreshConfig() RefreshConfig {
	return RefreshConfig{
		Timeout:                    DefaultRefreshTimeout,
		RotateRefreshToken:         true,
		RevokeAccessTokenOnRefresh: true,
		RevokeRefreshOnLogout:      true,
	}
}

func (c RefreshConfig) withDefaults() RefreshConfig {
	defaults := DefaultRefreshConfig()
	if c.Timeout == 0 {
		c.Timeout = defaults.Timeout
	}
	if !c.RotateRefreshToken && !c.RevokeAccessTokenOnRefresh && !c.RevokeRefreshOnLogout {
		c.RotateRefreshToken = defaults.RotateRefreshToken
		c.RevokeAccessTokenOnRefresh = defaults.RevokeAccessTokenOnRefresh
		c.RevokeRefreshOnLogout = defaults.RevokeRefreshOnLogout
	}
	return c
}

// LoginResult 同时承载 access（Kind=access）与 refresh（Kind=refresh）状态。
type LoginResult struct {
	TokenState   *TokenState `json:"token_state"`
	RefreshState *TokenState `json:"refresh_state,omitempty"`
}

type RefreshFlowOption = option.Option[refreshFlowOptions]

type refreshFlowOptions struct {
	nextRefreshToken TokenValue
	device           string
	metadata         json.RawMessage
}

func WithNextRefreshToken(token TokenValue) RefreshFlowOption {
	return func(opts *refreshFlowOptions) {
		opts.nextRefreshToken = TokenValue(strings.TrimSpace(string(token)))
	}
}

func WithRefreshDevice(device string) RefreshFlowOption {
	return func(opts *refreshFlowOptions) {
		opts.device = strings.TrimSpace(device)
	}
}

func WithRefreshMetadata(metadata json.RawMessage) RefreshFlowOption {
	return func(opts *refreshFlowOptions) {
		opts.metadata = cloneRawMessage(metadata)
	}
}

// LoginWithRefresh 登录并签发关联的 refresh token。
func (m *Manager) LoginWithRefresh(ctx context.Context, loginID string, accessToken, refreshToken TokenValue, opts ...LoginOption) (*LoginResult, error) {
	ctx = normalizeContext(ctx)
	refreshToken = TokenValue(strings.TrimSpace(string(refreshToken)))
	if refreshToken == "" {
		return nil, ErrEmptyRefreshToken
	}

	if storeKey(accessToken) == storeKey(refreshToken) {
		return nil, ErrNextRefreshTokenReuse
	}

	// 走 prepareLogin 拿到 Token 为存储键（哈希）的 access 状态，以便 refresh 关联链
	// （RefreshInfo.AccessToken）也存哈希键；交还调用方时再注入明文。
	loginOpts := loginOptions{loginType: DefaultLoginType}
	option.Apply(&loginOpts, opts...)
	accessState, err := m.prepareLogin(ctx, loginID, accessToken, loginOpts)
	if err != nil {
		return nil, err
	}

	refreshState := m.newRefreshState(refreshToken, accessState)
	if err := m.commitPair(ctx, accessState, refreshState, nil, accessToken); err != nil {
		return nil, err
	}
	m.publishTokenEvent(ctx, EventRefreshIssued, accessState)
	return &LoginResult{
		TokenState:   withPlaintextToken(accessState.Clone(), accessToken),
		RefreshState: withPlaintextToken(refreshState.Clone(), refreshToken),
	}, nil
}

func (m *Manager) newRefreshState(refreshToken TokenValue, access *TokenState) *TokenState {
	now := m.now()
	var expiresAt *time.Time
	if m.config.Refresh.Timeout > 0 {
		exp := now.Add(m.config.Refresh.Timeout).UTC()
		expiresAt = &exp
	}
	// access.Token 必须已是存储键（哈希）——所有调用方均经 prepareLogin 构造 access。
	// 于是 refresh 状态的 Token 与其关联的 AccessToken 一致地以哈希落库，无明文。
	return &TokenState{
		Token:        storeKey(refreshToken),
		Kind:         TokenKindRefresh,
		LoginID:      access.LoginID,
		LoginType:    access.LoginType,
		Device:       access.Device,
		CreatedAt:    now,
		LastActiveAt: now,
		ExpiresAt:    expiresAt,
		Status:       TokenStatusActive,
		Metadata:     cloneRawMessage(access.Metadata),
		Refresh:      &RefreshInfo{AccessToken: access.Token},
	}
}

// Refresh 用合法 refresh token 换新 access token。
func (m *Manager) Refresh(ctx context.Context, refreshToken, nextAccessToken TokenValue, opts ...RefreshFlowOption) (result *LoginResult, err error) {
	ctx = normalizeContext(ctx)
	refreshToken = TokenValue(strings.TrimSpace(string(refreshToken)))
	nextAccessToken = TokenValue(strings.TrimSpace(string(nextAccessToken)))
	if refreshToken == "" {
		return nil, ErrEmptyRefreshToken
	}
	if nextAccessToken == "" {
		return nil, ErrEmptyToken
	}

	flowOpts := refreshFlowOptions{}
	option.Apply(&flowOpts, opts...)
	if m.config.Refresh.RotateRefreshToken && flowOpts.nextRefreshToken == "" {
		return nil, ErrNextRefreshTokenRequired
	}
	if m.config.Refresh.RotateRefreshToken && flowOpts.nextRefreshToken == refreshToken {
		return nil, ErrNextRefreshTokenReuse
	}

	if nextAccessToken == refreshToken {
		return nil, ErrNextAccessTokenReuse
	}
	if m.config.Refresh.RotateRefreshToken && nextAccessToken == flowOpts.nextRefreshToken {
		return nil, ErrNextRefreshTokenReuse
	}
	key := storeKey(refreshToken)
	state, err := m.readRefresh(ctx, key, false)
	if err != nil {
		return nil, err
	}
	if err = m.validateNextAccessToken(state, nextAccessToken, flowOpts.nextRefreshToken); err != nil {
		return nil, err
	}
	// Both modes claim the refresh before touching access/session state. In
	// reusable mode consumed is an in-flight claim, reactivated only by its owner.
	state, err = m.readRefresh(ctx, key, true)
	if err != nil {
		return nil, err
	}
	var nextRefreshState *TokenState
	claim := state
	restore := !m.config.Refresh.RotateRefreshToken
	if restore {
		claim = state.Clone()
		claim.MarkConsumed(m.now())
		original := state.Clone()
		defer func() {
			if !restore {
				return
			}
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if cleanupErr := m.restoreRefresh(cleanup, claim, nextRefreshState, original); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("restore refresh token: %w", cleanupErr))
			}
		}()
	}
	if err = m.validateNextAccessToken(state, nextAccessToken, flowOpts.nextRefreshToken); err != nil {
		return nil, err
	}

	if m.config.Refresh.RevokeAccessTokenOnRefresh && state.Refresh != nil && state.Refresh.AccessToken != "" {
		// AccessToken 已是旧 access 的存储键（哈希），直接按键删除（幂等）并发布登出。
		if err := m.store.DeleteTokenState(ctx, state.Refresh.AccessToken); err != nil {
			return nil, err
		}
		m.publish(ctx, Event{
			Type:      EventLogout,
			LoginID:   state.LoginID,
			LoginType: state.LoginType,
		})
	}

	device := state.Device
	if flowOpts.device != "" {
		device = flowOpts.device
	}
	metadata := cloneRawMessage(state.Metadata)
	if len(flowOpts.metadata) > 0 {
		metadata = cloneRawMessage(flowOpts.metadata)
	}
	tokenState, err := m.prepareLogin(ctx, state.LoginID, nextAccessToken, loginOptions{
		fromRefresh: true,
		loginType:   state.LoginType,
		device:      device,
		metadata:    metadata,
	})
	if err != nil {
		return nil, err
	}

	now := m.now()
	if m.config.Refresh.RotateRefreshToken {
		nextRefreshState = m.newRefreshState(flowOpts.nextRefreshToken, tokenState)
		// RotatedFrom 是旧 refresh 的引用，同样以存储键（哈希）记录，避免明文落库。
		nextRefreshState.Refresh.RotatedFrom = key
		nextRefreshState.Refresh.LastUsedAt = utcTimePtr(now)
	} else {
		if state.Refresh == nil {
			state.Refresh = &RefreshInfo{}
		}
		state.Refresh.AccessToken = tokenState.Token
		state.Refresh.LastUsedAt = utcTimePtr(now)
		state.Device = tokenState.Device
		state.Metadata = cloneRawMessage(tokenState.Metadata)
		state.Touch(now)
		nextRefreshState = state
	}
	if err = m.commitPair(ctx, tokenState, nextRefreshState, claim, nextAccessToken); err != nil {
		return nil, err
	}
	restore = false

	m.publishTokenEvent(ctx, EventRefresh, tokenState)
	// 轮换模式返回新签发的 refresh 明文；非轮换沿用调用方传入的 refresh 明文。
	plaintextRefresh := refreshToken
	if m.config.Refresh.RotateRefreshToken {
		plaintextRefresh = flowOpts.nextRefreshToken
	}
	return &LoginResult{
		TokenState:   withPlaintextToken(tokenState.Clone(), nextAccessToken),
		RefreshState: withPlaintextToken(nextRefreshState.Clone(), plaintextRefresh),
	}, nil
}

// A failed commit may have taken effect. The read selects the expected
// snapshot; never use a peer's latest state as the CAS precondition.
func (m *Manager) restoreRefresh(ctx context.Context, claim, next, original *TokenState) error {
	ttl := m.remainingTTL(m.now(), original)
	if next == nil {
		return m.updateTokenState(ctx, claim, original, ttl)
	}
	current, found, err := m.store.GetTokenState(ctx, claim.Token)
	if err != nil {
		return err
	}
	if !found || current == nil {
		return ErrTokenInvalid
	}
	if current.IsConsumed() {
		return m.updateTokenState(ctx, claim, original, ttl)
	}
	// JSON stores compact and escape RawMessage. All other fields, including
	// the access link and deadline, must still match this request's commit.
	expected := *next
	if !bytes.Equal(current.Metadata, next.Metadata) && len(next.Metadata) != 0 {
		expected.Metadata, err = json.Marshal(next.Metadata)
		if err != nil {
			return err
		}
	}
	return m.updateTokenState(ctx, &expected, original, ttl)
}

// Stage an unusable credential. A temporary JSON string distinguishes this
// write even if the Store rounds timestamps. Only the stored snapshot can
// activate it. Activation replaces the marker with the caller's Metadata.
func (m *Manager) stage(ctx context.Context, next *TokenState) (*TokenState, error) {
	marker := `"` + rand.Text() + `"`
	pending := next.Clone()
	pending.Status = TokenStatusConsumed
	pending.Metadata = json.RawMessage(marker)
	if err := m.store.SaveTokenState(ctx, pending, m.remainingTTL(m.now(), next)); err != nil {
		return nil, err
	}
	stored, found, err := m.store.GetTokenState(ctx, next.Token)
	if err != nil {
		return nil, err
	}
	if !found || stored == nil || !stored.IsConsumed() || string(stored.Metadata) != marker {
		return nil, ErrTokenInvalid
	}
	check := *stored
	check.Normalize()
	if check.Token != next.Token || check.Kind != next.Kind || check.Subject() != next.Subject() {
		return nil, ErrTokenInvalid
	}
	next.CreatedAt = stored.CreatedAt
	return stored.Clone(), nil
}

// A failed response can follow a successful write. Only compensate fresh
// issuances, never an explicit CAS miss or a reusable refresh claim.
func (m *Manager) activateIssued(ctx context.Context, pending, issued *TokenState) error {
	ok, err := m.tryUpdateTokenState(ctx, pending, issued, m.remainingTTL(m.now(), issued))
	if err != nil {
		return m.rollbackIssued(ctx, issued, err)
	}
	if !ok {
		return ErrTokenInvalid
	}
	return nil
}

// Subject logout removes refresh claims before access. If it wins before
// refresh commits, the access stays inactive. If it wins afterwards, it
// sees the staged access and CAS cannot recreate a deleted key.
func (m *Manager) commitPair(ctx context.Context, access, refresh, claim *TokenState, plaintext TokenValue) error {
	pendingAccess, err := m.stage(ctx, access)
	if err != nil {
		return err
	}
	reusable := claim != nil && !m.config.Refresh.RotateRefreshToken
	if reusable {
		if err := m.updateTokenState(ctx, claim, refresh, m.remainingTTL(m.now(), refresh)); err != nil {
			return err
		}
	} else {
		pendingRefresh, err := m.stage(ctx, refresh)
		if err != nil {
			return err
		}
		if claim != nil {
			current, found, err := m.store.GetTokenState(ctx, claim.Token)
			if err != nil {
				return err
			}
			if !found || current == nil || !current.IsConsumed() || current.Kind != TokenKindRefresh ||
				current.Subject().Normalize() != claim.Subject().Normalize() || !current.CreatedAt.Equal(claim.CreatedAt) {
				return ErrRefreshTokenRevoked
			}
		}
		if err := m.activateIssued(ctx, pendingRefresh, refresh); err != nil {
			return err
		}
	}
	if err = m.activateIssued(ctx, pendingAccess, access); err == nil {
		err = m.finishLogin(ctx, access, plaintext)
	}
	if err != nil && !reusable {
		return m.rollbackIssued(ctx, refresh, err)
	}
	return err
}

// Undo only this issuance. The caller must supply a fresh key for each login.
func (m *Manager) rollbackIssued(ctx context.Context, issued *TokenState, cause error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	current, found, err := m.store.GetTokenState(cleanup, issued.Token)
	if err != nil || !found || current == nil {
		return errors.Join(cause, err)
	}
	revoked := current.Clone()
	revoked.Normalize()
	if revoked.Token != issued.Token || revoked.Kind != issued.Kind || revoked.Subject() != issued.Subject() ||
		!revoked.CreatedAt.Equal(issued.CreatedAt) || revoked.Status != TokenStatusActive {
		return cause
	}
	if issued.Refresh != nil && (revoked.Refresh == nil || revoked.Refresh.AccessToken != issued.Refresh.AccessToken) {
		return cause
	}
	if m.atomicStore == nil {
		return errors.Join(cause, m.store.DeleteTokenState(cleanup, issued.Token))
	}
	revoked.MarkRevoked(m.now())
	return errors.Join(cause, m.updateTokenState(cleanup, current, revoked, m.remainingTTL(m.now(), current)))
}

func (m *Manager) validateNextAccessToken(state *TokenState, nextAccessToken, nextRefreshToken TokenValue) error {
	if m.config.Refresh.RotateRefreshToken && state != nil && state.Refresh != nil && storeKey(nextRefreshToken) == state.Refresh.AccessToken {
		return ErrNextRefreshTokenReuse
	}
	if !m.config.Refresh.RevokeAccessTokenOnRefresh || state == nil || state.Refresh == nil || state.Refresh.AccessToken == "" {
		return nil
	}
	// state.Refresh.AccessToken 是旧 access 的存储键（哈希），故与新 access 的键比较。
	if storeKey(nextAccessToken) == state.Refresh.AccessToken {
		return ErrNextAccessTokenReuse
	}
	return nil
}

// Check both the preliminary read and the snapshot returned by the claim.
// Only the preliminary read can evict an expired credential.
func (m *Manager) readRefresh(ctx context.Context, key TokenValue, claim bool) (*TokenState, error) {
	var state *TokenState
	var ok bool
	var err error
	if claim {
		state, ok, err = m.consumeTokenState(ctx, key, TokenKindRefresh)
	} else {
		state, ok, err = m.store.GetTokenState(ctx, key)
	}
	if err != nil {
		return nil, err
	}
	if !ok || state == nil {
		return nil, ErrRefreshTokenNotFound
	}
	state = state.Clone()
	state.Normalize()
	if state.Kind != TokenKindRefresh {
		return nil, ErrUnsupportedKind
	}
	if state.Status != TokenStatusActive {
		return nil, ErrRefreshTokenRevoked
	}
	if state.IsExpired(m.now()) {
		if !claim {
			_ = m.store.DeleteTokenState(ctx, key)
		}
		return nil, ErrRefreshTokenExpired
	}
	return state, nil
}

// RevokeRefreshToken 撤销单个 refresh token。
func (m *Manager) RevokeRefreshToken(ctx context.Context, refreshToken TokenValue) error {
	ctx = normalizeContext(ctx)
	refreshToken = TokenValue(strings.TrimSpace(string(refreshToken)))
	if refreshToken == "" {
		return ErrEmptyRefreshToken
	}
	state, ok, err := m.store.GetTokenState(ctx, storeKey(refreshToken))
	if err != nil {
		return err
	}
	if !ok || state == nil {
		return ErrRefreshTokenNotFound
	}
	expected := state
	state = state.Clone()
	state.Normalize()
	if state.Kind != TokenKindRefresh {
		return ErrUnsupportedKind
	}
	accessToken := TokenValue("")
	if state.Refresh != nil {
		accessToken = state.Refresh.AccessToken
	}
	state.MarkRevoked(m.now())
	if err := m.updateTokenState(ctx, expected, state, m.remainingTTL(m.now(), state)); err != nil {
		return err
	}
	m.publish(ctx, Event{
		Type:      EventRefreshRevoked,
		LoginID:   state.LoginID,
		LoginType: state.LoginType,
		Token:     accessToken,
	})
	return nil
}

// RevokeRefreshByLoginID 撤销某登录主体下的全部 refresh token。
func (m *Manager) RevokeRefreshByLoginID(ctx context.Context, loginID string, opts ...LogoutOption) error {
	ctx = normalizeContext(ctx)
	loginID = strings.TrimSpace(loginID)
	if loginID == "" {
		return ErrEmptyLoginID
	}
	logoutOpts := logoutOptions{loginType: DefaultLoginType}
	option.Apply(&logoutOpts, opts...)
	subject := LoginSubject{LoginID: loginID, LoginType: logoutOpts.loginType}.Normalize()
	if err := m.revokeRefreshForSubject(ctx, subject); err != nil {
		return err
	}
	m.publish(ctx, Event{
		Type:      EventRefreshRevoked,
		LoginID:   subject.LoginID,
		LoginType: subject.LoginType,
	})
	return nil
}
