package storage_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
)

func TestOnlineStateAndEvents(t *testing.T) {
	initial := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	now := initial
	clock := core.Runtime{Now: func() time.Time { return now }}
	storeClients(t, clock, func(t *testing.T, open func() core.Store, _ func(time.Duration)) {
		now = initial
		store, observer := open(), open()
		bus := core.NewEventBus()
		m := core.NewManager(store, core.WithRuntime(clock), core.WithEventBus(bus))
		pair, err := m.LoginWithRefresh(ctx, "alice", "a", "r", core.WithLoginType("staff"))
		must(t, err)
		key := pair.RefreshState.Refresh.AccessToken
		var events []core.Event
		var visible []*core.TokenState
		bus.Register(core.ListenerFunc(func(_ context.Context, event core.Event) error {
			state, found, err := observer.GetTokenState(ctx, event.Token)
			must(t, err)
			if !found || state == nil {
				t.Fatal("event was published without a persisted access")
			}
			events = append(events, event)
			visible = append(visible, state.Clone())
			return nil
		}))

		on := initial.Add(time.Second)
		off := on.Add(time.Second)
		back := off.Add(time.Second)
		info := core.OnlineInfo{ConnectionID: "socket", UserAgent: "client", IP: "127.0.0.1"}
		for i, step := range []struct {
			at   time.Time
			info *core.OnlineInfo
			kind core.EventType
			want core.OnlineInfo
		}{
			{on, &info, core.EventOnline, core.OnlineInfo{OnlineAt: &on, ConnectionID: info.ConnectionID, UserAgent: info.UserAgent, IP: info.IP}},
			{off, nil, core.EventOffline, core.OnlineInfo{OnlineAt: &on, OfflineAt: &off, ConnectionID: info.ConnectionID, UserAgent: info.UserAgent, IP: info.IP}},
			{back, &core.OnlineInfo{}, core.EventOnline, core.OnlineInfo{OnlineAt: &back, OfflineAt: &off}},
		} {
			now = step.at
			if step.info == nil {
				must(t, m.MarkOffline(ctx, "a"))
			} else {
				must(t, m.MarkOnline(ctx, "a", *step.info))
			}
			if len(events) != i+1 || len(visible) != i+1 {
				t.Fatalf("step %d: events=%v", i, events)
			}
			event := events[i]
			if event.Type != step.kind || event.Token != key || event.LoginID != "alice" ||
				event.LoginType != "staff" || !event.Time.Equal(now) {
				t.Fatalf("step %d: unexpected event %+v", i, event)
			}
			persisted, found, err := observer.GetTokenState(ctx, key)
			must(t, err)
			if !found || persisted == nil {
				t.Fatal("access disappeared")
			}
			for _, state := range []*core.TokenState{visible[i], persisted} {
				if state.Status != core.TokenStatusActive || !state.LastActiveAt.Equal(now) ||
					!reflect.DeepEqual(state.Online, &step.want) || !state.ExpiresAt.Equal(*pair.TokenState.ExpiresAt) {
					t.Fatalf("step %d: unexpected persisted state %+v, online=%+v", i, state, state.Online)
				}
			}
		}
		// Refresh credentials cannot publish access online/offline events.
		if err := m.MarkOnline(ctx, "r", core.OnlineInfo{}); !errors.Is(err, core.ErrUnsupportedKind) {
			t.Fatal(err)
		}
		if err := m.MarkOffline(ctx, "r"); !errors.Is(err, core.ErrUnsupportedKind) {
			t.Fatal(err)
		}
		if len(events) != 3 {
			t.Fatalf("unsupported kind published events: %v", events)
		}
	})
}
