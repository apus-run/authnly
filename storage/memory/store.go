package memory

import (
	"context"
	"reflect"
	"sync"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/pkg/option"
)

var (
	_ core.Store       = (*Store)(nil)
	_ core.AtomicStore = (*Store)(nil)
)

type Store struct {
	mu       sync.RWMutex
	tokens   map[core.TokenValue]*tokenItem
	indexes  map[core.LoginSubject]map[core.TokenValue]struct{}
	sessions map[core.LoginSubject]*sessionItem
	now      core.NowFunc
}

type tokenItem struct {
	state     *core.TokenState
	expiresAt *time.Time
}

type sessionItem struct {
	session   *core.Session
	expiresAt *time.Time
}

// Option 定制内存 Store 的构造行为。
type Option = option.Option[Store]

// WithRuntime 注入运行时（主要是自定义时钟），用于测试中冻结时间。
// runtime.Now 为 nil 时保持默认时钟不变。
func WithRuntime(runtime core.Runtime) Option {
	return func(s *Store) {
		if runtime.Now != nil {
			s.now = runtime.Now
		}
	}
}

func NewStore(opts ...Option) *Store {
	s := &Store{
		tokens:   make(map[core.TokenValue]*tokenItem),
		indexes:  make(map[core.LoginSubject]map[core.TokenValue]struct{}),
		sessions: make(map[core.LoginSubject]*sessionItem),
		now:      core.DefaultRuntime().Now,
	}
	option.Apply(s, opts...)
	return s
}

func (s *Store) SaveTokenState(ctx context.Context, state *core.TokenState, ttl time.Duration) error {
	return s.saveTokenState(ctx, nil, state, ttl)
}

func (s *Store) CompareAndSwapTokenState(ctx context.Context, expected, next *core.TokenState, ttl time.Duration) (bool, error) {
	if expected == nil || next == nil || expected.Token != next.Token {
		return false, core.ErrTokenInvalid
	}
	err := s.saveTokenState(ctx, expected, next, ttl)
	if err == core.ErrTokenInvalid {
		return false, nil
	}
	return err == nil, err
}

func (s *Store) saveTokenState(ctx context.Context, expected, state *core.TokenState, ttl time.Duration) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	if state == nil {
		return core.ErrEmptyToken
	}
	clone := state.Clone()
	if clone.Token == "" {
		return core.ErrEmptyToken
	}
	clone.Normalize()
	if clone.LoginID == "" && clone.Kind != core.TokenKindNonce {
		return core.ErrEmptyLoginID
	}

	expiresAt := expirationFromState(s.now(), clone, ttl)

	s.mu.Lock()
	defer s.mu.Unlock()

	if expected != nil {
		old, ok := s.tokens[clone.Token]
		if !ok || old.isExpired(s.now()) || !reflect.DeepEqual(old.state, expected) {
			return core.ErrTokenInvalid
		}
	}
	if old, ok := s.tokens[clone.Token]; ok && old.state != nil {
		s.removeIndexLocked(old.state.Subject(), clone.Token)
	}

	s.tokens[clone.Token] = &tokenItem{
		state:     clone,
		expiresAt: expiresAt,
	}
	s.addIndexLocked(clone.Subject(), clone.Token)
	return nil
}

func (s *Store) GetTokenState(ctx context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	if err := contextErr(ctx); err != nil {
		return nil, false, err
	}

	now := s.now()
	s.mu.RLock()
	item, ok := s.tokens[token]
	if !ok {
		s.mu.RUnlock()
		return nil, false, nil
	}
	if !item.isExpired(now) {
		state := item.state.Clone()
		s.mu.RUnlock()
		return state, true, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok = s.tokens[token]
	if !ok {
		return nil, false, nil
	}
	if item.isExpired(now) {
		s.deleteTokenLocked(token)
		return nil, false, nil
	}
	return item.state.Clone(), true, nil
}

func (s *Store) ConsumeTokenState(ctx context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	return s.consumeTokenState(ctx, token, "")
}

func (s *Store) ConsumeTokenStateOfKind(ctx context.Context, token core.TokenValue, kind core.TokenKind) (*core.TokenState, bool, error) {
	if kind == "" {
		return nil, false, core.ErrUnsupportedKind
	}
	return s.consumeTokenState(ctx, token, kind)
}

func (s *Store) consumeTokenState(ctx context.Context, token core.TokenValue, kind core.TokenKind) (*core.TokenState, bool, error) {
	if err := contextErr(ctx); err != nil {
		return nil, false, err
	}

	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()

	item, ok := s.tokens[token]
	if !ok || item.state == nil {
		return nil, false, nil
	}
	if item.isExpired(now) {
		s.deleteTokenLocked(token)
		return nil, false, nil
	}
	// 返回消费前快照。
	snapshot := item.state.Clone()
	if item.state.IsActive(now) && (kind == "" || item.state.Kind == kind) {
		item.state.MarkConsumed(now)
	}
	return snapshot, true, nil
}

func (s *Store) DeleteTokenState(ctx context.Context, token core.TokenValue) error {
	if err := contextErr(ctx); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteTokenLocked(token)
	return nil
}

func (s *Store) FindTokenStates(ctx context.Context, subject core.LoginSubject, kinds ...core.TokenKind) ([]*core.TokenState, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	key := subject.Normalize()
	now := s.now()

	s.mu.Lock()
	defer s.mu.Unlock()

	tokens := s.indexes[key]
	result := make([]*core.TokenState, 0, len(tokens))
	for token := range tokens {
		item, ok := s.tokens[token]
		if !ok {
			delete(tokens, token)
			continue
		}
		if item.isExpired(now) {
			s.deleteTokenLocked(token)
			continue
		}
		if !core.MatchKind(item.state.Kind, kinds...) {
			continue
		}
		result = append(result, item.state.Clone())
	}
	if len(s.indexes[key]) == 0 {
		delete(s.indexes, key)
	}
	return result, nil
}

func (s *Store) DeleteTokenStates(ctx context.Context, subject core.LoginSubject, kinds ...core.TokenKind) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	key := subject.Normalize()

	s.mu.Lock()
	defer s.mu.Unlock()

	for token := range s.indexes[key] {
		item, ok := s.tokens[token]
		if !ok {
			continue
		}
		if item.state != nil && !core.MatchKind(item.state.Kind, kinds...) {
			continue
		}
		s.deleteTokenLocked(token)
	}
	return nil
}

func (s *Store) SaveSession(ctx context.Context, session *core.Session, ttl time.Duration) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	if session == nil {
		return core.ErrEmptySessionID
	}
	key := session.Subject.Normalize()
	if key.IsZero() {
		return core.ErrEmptySessionID
	}

	var expiresAt *time.Time
	if ttl > 0 {
		exp := s.now().Add(ttl).UTC()
		expiresAt = &exp
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessions[key] = &sessionItem{
		session:   session.Clone(),
		expiresAt: expiresAt,
	}
	return nil
}

func (s *Store) EnsureSession(ctx context.Context, subject core.LoginSubject, ttl time.Duration) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	subject = subject.Normalize()
	if subject.IsZero() {
		return core.ErrEmptySessionID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	item := s.sessions[subject]
	if item == nil || item.isExpired(now) {
		item = &sessionItem{session: core.NewSessionForSubject(subject)}
		s.sessions[subject] = item
	}
	// Existing Data is owned by SaveSession, not by a lifetime update.
	item.expiresAt = nil
	if ttl > 0 {
		expires := now.Add(ttl).UTC()
		item.expiresAt = &expires
	}
	return nil
}

func (s *Store) GetSession(ctx context.Context, subject core.LoginSubject) (*core.Session, bool, error) {
	if err := contextErr(ctx); err != nil {
		return nil, false, err
	}
	key := subject.Normalize()

	now := s.now()
	s.mu.RLock()
	item, ok := s.sessions[key]
	if !ok {
		s.mu.RUnlock()
		return nil, false, nil
	}
	if !item.isExpired(now) {
		session := item.session.Clone()
		s.mu.RUnlock()
		return session, true, nil
	}
	s.mu.RUnlock()

	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok = s.sessions[key]
	if !ok {
		return nil, false, nil
	}
	if item.isExpired(now) {
		delete(s.sessions, key)
		return nil, false, nil
	}
	return item.session.Clone(), true, nil
}

func (s *Store) DeleteSession(ctx context.Context, subject core.LoginSubject) error {
	if err := contextErr(ctx); err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sessions, subject.Normalize())
	return nil
}

func (s *Store) addIndexLocked(subject core.LoginSubject, token core.TokenValue) {
	key := subject.Normalize()
	if s.indexes[key] == nil {
		s.indexes[key] = make(map[core.TokenValue]struct{})
	}
	s.indexes[key][token] = struct{}{}
}

func (s *Store) removeIndexLocked(subject core.LoginSubject, token core.TokenValue) {
	key := subject.Normalize()
	tokens := s.indexes[key]
	if tokens == nil {
		return
	}
	delete(tokens, token)
	if len(tokens) == 0 {
		delete(s.indexes, key)
	}
}

func (s *Store) deleteTokenLocked(token core.TokenValue) {
	item, ok := s.tokens[token]
	if !ok {
		return
	}
	if item.state != nil {
		s.removeIndexLocked(item.state.Subject(), token)
	}
	delete(s.tokens, token)
}

func (i *tokenItem) isExpired(now time.Time) bool {
	if i == nil {
		return true
	}
	if i.expiresAt != nil && !now.Before(*i.expiresAt) {
		return true
	}
	return i.state != nil && i.state.IsExpired(now)
}

func (i *sessionItem) isExpired(now time.Time) bool {
	return i == nil || (i.expiresAt != nil && !now.Before(*i.expiresAt))
}

func expirationFromState(now time.Time, state *core.TokenState, ttl time.Duration) *time.Time {
	if state == nil {
		return nil
	}
	return state.EffectiveExpiresAt(now, ttl)
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
