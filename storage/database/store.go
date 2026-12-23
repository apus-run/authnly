// Package database 基于 github.com/apus-run/gala/components/db 实现 core.Store。
//
// 表结构（建议，由 Migrate 自动建表）：
//
//	token_states(token PK, kind, login_id, login_type, status, device, state_json,
//	             expires_at, last_active_at, created_at)
//	  索引 idx_token_states_subject(login_id, login_type, kind)
//	sessions(login_id, login_type 复合主键, data_json, expires_at, created_at)
//
// access / refresh / nonce 统一以 TokenState 表达，通过 kind 列区分。完整领域对象
// 序列化进 state_json，其余列用于过滤、索引与原子消费。数据库无自动过期能力，
// 过期由 expires_at 列过滤 + 读时惰性物理删除实现。
package database

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/pkg/option"
	"github.com/apus-run/gala/components/db"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

var (
	_ core.Store       = (*Store)(nil)
	_ core.AtomicStore = (*Store)(nil)
)

// tokenStateRecord 是统一 token 状态的持久化行。完整 TokenState 存于 StateJSON，
// 其余列用于按主体/kind 索引、过期过滤与原子消费。
type tokenStateRecord struct {
	Token        string     `gorm:"column:token;primaryKey;size:255"`
	Kind         string     `gorm:"column:kind;size:32;index:idx_token_states_subject,priority:3"`
	LoginID      string     `gorm:"column:login_id;size:255;index:idx_token_states_subject,priority:1"`
	LoginType    string     `gorm:"column:login_type;size:64;index:idx_token_states_subject,priority:2"`
	Status       string     `gorm:"column:status;size:32;index"`
	Device       string     `gorm:"column:device;size:255"`
	StateJSON    []byte     `gorm:"column:state_json;type:text;not null"`
	ExpiresAt    *time.Time `gorm:"column:expires_at;index"`
	LastActiveAt time.Time  `gorm:"column:last_active_at"`
	CreatedAt    time.Time  `gorm:"column:created_at"`
}

func (tokenStateRecord) TableName() string { return "token_states" }

// sessionRecord 是登录主体级 Session 的持久化行，按 (login_id, login_type) 唯一。
type sessionRecord struct {
	LoginID   string     `gorm:"column:login_id;primaryKey;size:255"`
	LoginType string     `gorm:"column:login_type;primaryKey;size:64"`
	DataJSON  []byte     `gorm:"column:data_json;type:text;not null"`
	ExpiresAt *time.Time `gorm:"column:expires_at;index"`
	CreatedAt time.Time  `gorm:"column:created_at"`
}

func (sessionRecord) TableName() string { return "sessions" }

// Store 是 core.Store 的数据库实现，依赖 db.Provider 提供 GORM 会话。
type Store struct {
	db  db.Provider
	now core.NowFunc
}

// Option 定制数据库 Store 的构造行为。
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

// NewStore 基于 db.Provider 构造数据库 Store。provider 为 nil 时返回 nil。
func NewStore(provider db.Provider, opts ...Option) *Store {
	if provider == nil {
		return nil
	}
	s := &Store{
		db:  provider,
		now: core.DefaultRuntime().Now,
	}
	option.Apply(s, opts...)
	return s
}

// Migrate 自动建表，应在使用 Store 前调用一次。对已存在的旧表会补充 kind/status 列。
func (s *Store) Migrate(ctx context.Context) error {
	conn := s.db.DB(ctx)
	if conn.Name() == "mysql" {
		// MariaDB and MySQL often default to case-insensitive primary keys.
		// Only set defaults for new tables. Rebuilding existing keys is an
		// explicit operator migration, never a side effect of application startup.
		var unsafeColumns []string
		err := conn.Raw(`SELECT CONCAT(table_name,'.',column_name) FROM information_schema.columns
		WHERE table_schema = DATABASE() AND table_name IN ('sessions','token_states')
		AND column_name IN ('login_id','login_type') AND RIGHT(collation_name,4) <> '_bin'`).Scan(&unsafeColumns).Error
		if err != nil {
			return err
		}
		if len(unsafeColumns) != 0 {
			return fmt.Errorf("authnly: migrate subject columns %v to a binary collation before use", unsafeColumns)
		}
		conn = conn.Set("gorm:table_options", "CHARACTER SET utf8mb4 COLLATE utf8mb4_bin")
	}
	if err := conn.AutoMigrate(&tokenStateRecord{}, &sessionRecord{}); err != nil {
		return err
	}

	// Old rows predate the kind index. Use the same defaults as point reads
	// without relabeling an explicit refresh or nonce in state_json.
	const missing = "(kind IS NULL OR kind = '' OR login_type IS NULL OR login_type = '')"
	var rows []tokenStateRecord
	return conn.Select("token", "state_json").Where(missing).FindInBatches(&rows, 100, func(tx *gorm.DB, _ int) error {
		for _, row := range rows {
			state, err := decodeTokenState(row.StateJSON)
			if err != nil {
				return err
			}
			fields := map[string]any{
				"kind":       gorm.Expr("COALESCE(NULLIF(kind, ''), ?)", state.Kind),
				"login_type": gorm.Expr("COALESCE(NULLIF(login_type, ''), ?)", state.LoginType),
			}
			if tx.Name() == "sqlite" {
				// Legacy TEXT and []byte parameters compare unequal in SQLite.
				// Keep the bytes intact for the CAS and consume predicates.
				fields["state_json"] = gorm.Expr("CAST(state_json AS BLOB)")
			}
			if err := tx.Model(&tokenStateRecord{}).Where(missing).Where("token = ?", row.Token).
				UpdateColumns(fields).Error; err != nil {
				return err
			}
		}
		return nil
	}).Error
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

	clone.ExpiresAt = clone.EffectiveExpiresAt(s.now(), ttl)
	data, err := json.Marshal(clone)
	if err != nil {
		return err
	}
	record := tokenStateRecord{
		Token:        string(clone.Token),
		Kind:         string(clone.Kind),
		LoginID:      clone.LoginID,
		LoginType:    clone.LoginType,
		Status:       string(clone.Status),
		Device:       clone.Device,
		StateJSON:    data,
		ExpiresAt:    clone.ExpiresAt,
		LastActiveAt: clone.LastActiveAt,
		CreatedAt:    clone.CreatedAt,
	}
	if expected != nil {
		var old tokenStateRecord
		if err := s.db.DB(ctx).Where("token = ?", record.Token).First(&old).Error; err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return core.ErrTokenInvalid
			}
			return err
		}
		previous, err := decodeTokenState(old.StateJSON)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(previous, expected) {
			return core.ErrTokenInvalid
		}
		result := s.db.DB(ctx).Model(&tokenStateRecord{}).
			Where("token = ? AND state_json = ? AND (expires_at IS NULL OR expires_at > ?)", record.Token, old.StateJSON, s.now()).
			Select("kind", "login_id", "login_type", "status", "device", "state_json", "expires_at", "last_active_at", "created_at").Updates(&record)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return core.ErrTokenInvalid
		}
		return nil
	}
	// token 为主键，重复保存（含主体变更）以全列覆盖更新。
	return s.db.DB(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "token"}},
		UpdateAll: true,
	}).Create(&record).Error
}

func (s *Store) GetTokenState(ctx context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	if err := contextErr(ctx); err != nil {
		return nil, false, err
	}

	var record tokenStateRecord
	err := s.db.DB(ctx).Where("token = ?", string(token)).First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	state, err := decodeTokenState(record.StateJSON)
	if err != nil {
		return nil, false, err
	}

	// 过期判定依据落库的 expires_at 列（已编码 ttl 与 state.ExpiresAt 中较早者）。
	if record.ExpiresAt != nil && !s.now().UTC().Before(record.ExpiresAt.UTC()) {
		if err := s.db.DB(ctx).Where("token = ? AND state_json = ? AND expires_at <= ?", string(token), record.StateJSON, s.now()).Delete(&tokenStateRecord{}).Error; err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}
	return state, true, nil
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

	var (
		state *core.TokenState
		found bool
	)
	err := s.db.DB(ctx).Transaction(func(tx *gorm.DB) error {
		var record tokenStateRecord
		err := tx.Clauses(clause.Locking{Strength: "UPDATE"}).
			Where("token = ?", string(token)).
			First(&record).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		decoded, err := decodeTokenState(record.StateJSON)
		if err != nil {
			return err
		}

		now := s.now().UTC()
		expired := record.ExpiresAt != nil && !now.Before(record.ExpiresAt.UTC())
		if expired {
			// 过期等同不存在：按快照条件删除，避免 SQLite 忽略 FOR UPDATE 时误删并发重签的新行。
			return tx.Where("token = ? AND state_json = ? AND expires_at <= ?", string(token), record.StateJSON, now).Delete(&tokenStateRecord{}).Error
		}

		found = true
		// 返回消费前快照。
		state = decoded.Clone()
		if !decoded.IsActive(now) || (kind != "" && decoded.Kind != kind) {
			return nil
		}

		consumed := decoded.Clone()
		consumed.MarkConsumed(now)
		data, err := json.Marshal(consumed)
		if err != nil {
			return err
		}
		result := tx.Model(&tokenStateRecord{}).
			Where("token = ? AND (status = ? OR status = '' OR status IS NULL) AND state_json = ? AND (expires_at IS NULL OR expires_at > ?)", string(token), string(core.TokenStatusActive), record.StateJSON, now).
			Updates(map[string]any{"status": string(core.TokenStatusConsumed), "state_json": data})
		if result.Error != nil {
			return result.Error
		}
		// 不能仅凭 SELECT 时读到的 active 快照就判定消费成功：SQLite 等方言会
		// 静默丢弃 FOR UPDATE，两个并发事务可同时读到 active。以本事务 UPDATE
		// 实际命中的行数为准——命中 0 行说明消费权已被其它事务抢走，回读当前行
		// 返回其真实（已 consumed）快照，让上层的重放检测生效，杜绝 nonce/refresh 双花。
		if result.RowsAffected == 0 {
			var current tokenStateRecord
			if err := tx.Where("token = ?", string(token)).First(&current).Error; err != nil {
				if errors.Is(err, gorm.ErrRecordNotFound) {
					found = false
					state = nil
					return nil
				}
				return err
			}
			reloaded, err := decodeTokenState(current.StateJSON)
			if err != nil {
				return err
			}
			if reloaded.IsActive(now) && (kind == "" || reloaded.Kind == kind) {
				return core.ErrTokenInvalid
			}
			state = reloaded.Clone()
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	return state, found, nil
}

func (s *Store) DeleteTokenState(ctx context.Context, token core.TokenValue) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	return s.db.DB(ctx).Where("token = ?", string(token)).Delete(&tokenStateRecord{}).Error
}

func (s *Store) FindTokenStates(ctx context.Context, subject core.LoginSubject, kinds ...core.TokenKind) ([]*core.TokenState, error) {
	if err := contextErr(ctx); err != nil {
		return nil, err
	}
	key := subject.Normalize()
	now := s.now()

	// 读时惰性清理：先物理删除该主体下已过期的记录，对齐 memory 的淘汰语义。
	if err := s.db.DB(ctx).
		Where("login_id = ? AND login_type = ? AND expires_at IS NOT NULL AND expires_at <= ?", key.LoginID, key.LoginType, now).
		Delete(&tokenStateRecord{}).Error; err != nil {
		return nil, err
	}

	query := s.db.DB(ctx).Where("login_id = ? AND login_type = ?", key.LoginID, key.LoginType)
	if kindStrings := kindsToStrings(kinds); len(kindStrings) > 0 {
		query = query.Where("kind IN ?", kindStrings)
	}

	var records []tokenStateRecord
	if err := query.Find(&records).Error; err != nil {
		return nil, err
	}

	result := make([]*core.TokenState, 0, len(records))
	for i := range records {
		state, err := decodeTokenState(records[i].StateJSON)
		if err != nil {
			return nil, err
		}
		result = append(result, state)
	}
	return result, nil
}

func (s *Store) DeleteTokenStates(ctx context.Context, subject core.LoginSubject, kinds ...core.TokenKind) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	key := subject.Normalize()
	query := s.db.DB(ctx).Where("login_id = ? AND login_type = ?", key.LoginID, key.LoginType)
	if kindStrings := kindsToStrings(kinds); len(kindStrings) > 0 {
		query = query.Where("kind IN ?", kindStrings)
	}
	return query.Delete(&tokenStateRecord{}).Error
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

	data, err := json.Marshal(session.Clone())
	if err != nil {
		return err
	}
	var expiresAt *time.Time
	if ttl > 0 {
		exp := s.now().Add(ttl).UTC()
		expiresAt = &exp
	}
	record := sessionRecord{
		LoginID:   key.LoginID,
		LoginType: key.LoginType,
		DataJSON:  data,
		ExpiresAt: expiresAt,
		CreatedAt: s.now().UTC(),
	}
	return s.db.DB(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "login_id"}, {Name: "login_type"}},
		DoUpdates: clause.AssignmentColumns([]string{"data_json", "expires_at"}),
	}).Create(&record).Error
}

func (s *Store) EnsureSession(ctx context.Context, subject core.LoginSubject, ttl time.Duration) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	subject = subject.Normalize()
	if subject.IsZero() {
		return core.ErrEmptySessionID
	}
	now := s.now().UTC()
	var expires *time.Time
	if ttl > 0 {
		deadline := now.Add(ttl)
		expires = &deadline
	}
	data, err := json.Marshal(core.NewSessionForSubject(subject))
	if err != nil {
		return err
	}
	record := sessionRecord{LoginID: subject.LoginID, LoginType: subject.LoginType, DataJSON: data, ExpiresAt: expires, CreatedAt: now}
	// One upsert: reset only an expired row, otherwise preserve its data. Updating
	// expires_at last keeps the CASE expressions bound to the previous lifetime.
	return s.db.DB(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "login_id"}, {Name: "login_type"}},
		DoUpdates: clause.Set{
			{Column: clause.Column{Name: "data_json"}, Value: clause.Expr{SQL: "CASE WHEN sessions.expires_at <= ? THEN ? ELSE sessions.data_json END", Vars: []any{now, data}}},
			{Column: clause.Column{Name: "created_at"}, Value: clause.Expr{SQL: "CASE WHEN sessions.expires_at <= ? THEN ? ELSE sessions.created_at END", Vars: []any{now, now}}},
			{Column: clause.Column{Name: "expires_at"}, Value: expires},
		},
	}).Create(&record).Error
}

func (s *Store) GetSession(ctx context.Context, subject core.LoginSubject) (*core.Session, bool, error) {
	if err := contextErr(ctx); err != nil {
		return nil, false, err
	}
	key := subject.Normalize()

	var record sessionRecord
	err := s.db.DB(ctx).
		Where("login_id = ? AND login_type = ?", key.LoginID, key.LoginType).
		First(&record).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}

	if record.ExpiresAt != nil && !s.now().UTC().Before(record.ExpiresAt.UTC()) {
		if err := s.db.DB(ctx).
			Where("login_id = ? AND login_type = ? AND expires_at <= ?", key.LoginID, key.LoginType, s.now()).
			Delete(&sessionRecord{}).Error; err != nil {
			return nil, false, err
		}
		return nil, false, nil
	}

	session := new(core.Session)
	if err := json.Unmarshal(record.DataJSON, session); err != nil {
		return nil, false, err
	}
	return session, true, nil
}

func (s *Store) DeleteSession(ctx context.Context, subject core.LoginSubject) error {
	if err := contextErr(ctx); err != nil {
		return err
	}
	key := subject.Normalize()
	return s.db.DB(ctx).
		Where("login_id = ? AND login_type = ?", key.LoginID, key.LoginType).
		Delete(&sessionRecord{}).Error
}

func decodeTokenState(data []byte) (*core.TokenState, error) {
	state := new(core.TokenState)
	if err := json.Unmarshal(data, state); err != nil {
		return nil, err
	}
	state.Normalize()
	return state, nil
}

func kindsToStrings(kinds []core.TokenKind) []string {
	if len(kinds) == 0 {
		return nil
	}
	result := make([]string, 0, len(kinds))
	for _, k := range kinds {
		result = append(result, string(k))
	}
	return result
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}
