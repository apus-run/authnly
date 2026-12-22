package core_test

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
)

func TestAsyncEventBusDispatchErrorAndPanicHandling(t *testing.T) {
	var handled int32
	var observed int32
	bus := core.NewAsyncEventBus(
		core.WithEventQueueSize(4),
		core.WithEventWorkerCount(2),
		core.WithEventErrorHandler(func(context.Context, core.Event, error) {
			atomic.AddInt32(&observed, 1)
		}),
	)
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
		atomic.AddInt32(&handled, 1)
		return errors.New("listener failed")
	}))
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
		panic("boom")
	}))

	bus.Publish(context.Background(), core.Event{Type: core.EventLogin, LoginID: "1001"})
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := bus.Flush(ctx); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if atomic.LoadInt32(&handled) != 1 {
		t.Fatalf("listener was not called")
	}
	if atomic.LoadInt32(&observed) != 2 {
		t.Fatalf("expected error handler to observe error and panic, got %d", observed)
	}
	if err := bus.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

func TestAsyncEventBusSnapshotsListenersAtPublish(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	var lateHandled, queuedHandled int32
	bus := core.NewAsyncEventBus(
		core.WithEventQueueSize(2),
		core.WithEventWorkerCount(1),
	)
	bus.Register(core.ListenerFunc(func(_ context.Context, event core.Event) error {
		switch event.LoginID {
		case "block":
			close(started)
			<-release
		case "queued":
			atomic.AddInt32(&queuedHandled, 1)
		}
		return nil
	}))

	bus.Publish(context.Background(), core.Event{Type: core.EventLogin, LoginID: "block"})
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("blocking listener was not started")
	}
	bus.Publish(context.Background(), core.Event{Type: core.EventLogin, LoginID: "queued"})
	bus.Clear()
	bus.Register(core.ListenerFunc(func(_ context.Context, event core.Event) error {
		if event.LoginID == "queued" {
			atomic.AddInt32(&lateHandled, 1)
		}
		return nil
	}))
	close(release)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := bus.Flush(ctx); err != nil {
		t.Fatalf("Flush failed: %v", err)
	}
	if atomic.LoadInt32(&queuedHandled) != 1 {
		t.Fatal("Clear removed the listener of a queued event")
	}
	if atomic.LoadInt32(&lateHandled) != 0 {
		t.Fatal("listener registered after Publish should not receive queued event")
	}
	if err := bus.Close(ctx); err != nil {
		t.Fatalf("Close failed: %v", err)
	}
}

// Expose the point where Publish has taken its listener snapshot and is
// waiting for queue capacity. No sleeps or private bus fields are needed.
type publishContext struct {
	context.Context
	ready chan struct{}
}

func (c publishContext) Done() <-chan struct{} {
	select {
	case <-c.ready:
	default:
		close(c.ready)
	}
	return c.Context.Done()
}

func TestAsyncEventBusFullQueueReentry(t *testing.T) {
	bus := core.NewAsyncEventBus(core.WithEventQueueSize(1))
	started := make(chan struct{})
	ready := make(chan struct{})
	queued, cancelQueued := context.WithCancel(t.Context())
	defer cancelQueued()
	var delivered []string
	bus.Register(core.ListenerFunc(func(ctx context.Context, e core.Event) error {
		delivered = append(delivered, e.LoginID)
		switch e.LoginID {
		case "first":
			close(started)
			<-ready
			// The queue is full. A cancelled nested send must return, and
			// registration must not wait for the producer needing this worker.
			bus.Register(core.ListenerFunc(func(context.Context, core.Event) error { t.Error("late delivery"); return nil }))
			bus.Publish(queued, core.Event{LoginID: "nested"})
		case "queued":
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Error("lost queued request context")
			}
		}
		return nil
	}))
	bus.Publish(t.Context(), core.Event{LoginID: "first"})
	<-started
	bus.Publish(queued, core.Event{LoginID: "queued"})
	cancelQueued()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	bus.Publish(publishContext{ctx, ready}, core.Event{LoginID: "third"})
	if err := bus.Close(t.Context()); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(delivered, []string{"first", "queued", "third"}) {
		t.Fatalf("delivered %v, publisher error %v", delivered, ctx.Err())
	}
}

func TestAsyncEventBusConcurrentFlush(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	bus := core.NewAsyncEventBus(core.WithEventWorkerCount(2))
	var handled atomic.Int32
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
		handled.Add(1)
		return nil
	}))
	const count = 10000
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range count {
			bus.Publish(ctx, core.Event{})
		}
	}()
	for range count {
		if err := bus.Flush(ctx); err != nil {
			t.Fatal(err)
		}
	}
	<-done
	if err := bus.Close(ctx); err != nil || handled.Load() != count {
		t.Fatalf("close: %v, handled %d", err, handled.Load())
	}
}

func TestAsyncEventBusCancelAndRetry(t *testing.T) {
	bus := core.NewAsyncEventBus()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := bus.Flush(ctx); err != nil {
		t.Fatalf("idle flush: %v", err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	var handled atomic.Int32
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
		if handled.Add(1) == 1 {
			close(started)
			<-release
		}
		return nil
	}))
	bus.Publish(t.Context(), core.Event{})
	<-started
	for _, wait := range []func(context.Context) error{bus.Flush, bus.Close} {
		if err := wait(ctx); !errors.Is(err, context.Canceled) {
			t.Errorf("waiting for blocked job: %v", err)
		}
	}
	bus.Publish(t.Context(), core.Event{})
	close(release)
	for range 2 {
		if err := bus.Close(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if handled.Load() != 1 {
		t.Fatal("accepted job after Close")
	}
}

func TestAsyncEventBusCanceledPublisherAndNextBurst(t *testing.T) {
	bus := core.NewAsyncEventBus(core.WithEventQueueSize(1))
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, release := make(chan struct{}), make(chan struct{})
	var delivered []string
	bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
		if e.LoginID == "first" {
			close(started)
			<-release
		}
		delivered = append(delivered, e.LoginID)
		return nil
	}))
	bus.Publish(ctx, core.Event{LoginID: "first"})
	<-started
	bus.Publish(ctx, core.Event{LoginID: "queued"})
	blocked, abort := context.WithCancel(ctx)
	ready, stopped := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(stopped)
		bus.Publish(publishContext{blocked, ready}, core.Event{LoginID: "canceled"})
	}()
	<-ready
	abort()
	<-stopped
	close(release)
	if err := bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	bus.Publish(ctx, core.Event{LoginID: "next"})
	if err := bus.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(delivered, []string{"first", "queued", "next"}) {
		t.Fatal(delivered)
	}
}

// Stop a waiter after it has subscribed to the current busy interval.
type pausedWait struct {
	context.Context
	ready, resume chan struct{}
}

func (c pausedWait) Done() <-chan struct{} {
	close(c.ready)
	<-c.resume
	return c.Context.Done()
}

func TestAsyncEventBusFlushDoesNotWaitForNextBurst(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	bus := core.NewAsyncEventBus()
	release := make(chan struct{})
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error { <-release; return nil }))
	bus.Publish(ctx, core.Event{})
	wait := pausedWait{ctx, make(chan struct{}), make(chan struct{})}
	done := make(chan error, 1)
	go func() { done <- bus.Flush(wait) }()
	<-wait.ready
	release <- struct{}{}
	if err := bus.Flush(ctx); err != nil {
		t.Fatal(err)
	}
	bus.Publish(ctx, core.Event{})
	close(wait.resume)
	if err := <-done; err != nil {
		t.Error(err)
	}
	close(release)
	if err := bus.Close(ctx); err != nil {
		t.Fatal(err)
	}
}
