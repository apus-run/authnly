package core

import (
	"context"
	"sync"

	"github.com/apus-run/authnly/pkg/option"
)

type EventErrorHandler func(ctx context.Context, event Event, err error)

type AsyncEventBus struct {
	mu sync.Mutex
	// Register only appends and Clear detaches. Published prefixes stay immutable.
	listeners    []Listener
	queue        chan asyncEventJob
	workerCount  int
	errorHandler EventErrorHandler

	pending   int
	idle      chan struct{}
	closeOnce sync.Once
	closed    bool
}

type asyncEventJob struct {
	ctx          context.Context
	event        Event
	listeners    []Listener
	errorHandler EventErrorHandler
}

type AsyncEventBusOption = option.Option[AsyncEventBus]

func WithEventQueueSize(size int) AsyncEventBusOption {
	return func(b *AsyncEventBus) {
		if size > 0 {
			b.queue = make(chan asyncEventJob, size)
		}
	}
}

func WithEventWorkerCount(count int) AsyncEventBusOption {
	return func(b *AsyncEventBus) {
		if count > 0 {
			b.workerCount = count
		}
	}
}

func WithEventErrorHandler(handler EventErrorHandler) AsyncEventBusOption {
	return func(b *AsyncEventBus) {
		b.errorHandler = handler
	}
}

func NewAsyncEventBus(opts ...AsyncEventBusOption) *AsyncEventBus {
	b := &AsyncEventBus{
		queue:       make(chan asyncEventJob, 64),
		workerCount: 1,
	}
	option.Apply(b, opts...)
	if b.queue == nil {
		b.queue = make(chan asyncEventJob, 64)
	}
	if b.workerCount <= 0 {
		b.workerCount = 1
	}
	for i := 0; i < b.workerCount; i++ {
		go b.worker()
	}
	return b
}

func (b *AsyncEventBus) Register(listener Listener) {
	if listener == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listeners = append(b.listeners, listener)
}

func (b *AsyncEventBus) Publish(ctx context.Context, event Event) {
	ctx = normalizeContext(ctx)
	if ctx.Err() != nil {
		return
	}
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.pending++
	job := asyncEventJob{
		ctx:          ctx,
		event:        event,
		listeners:    b.listeners,
		errorHandler: b.errorHandler,
	}
	// Close waits for this job. Release the lock before a full queue can
	// block a worker that needs to register or clear listeners.
	b.mu.Unlock()
	select {
	case b.queue <- job:
	case <-ctx.Done():
		b.done()
	}
}

func (b *AsyncEventBus) Clear() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listeners = nil
}

func (b *AsyncEventBus) ListenerCount() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.listeners)
}

func (b *AsyncEventBus) done() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.pending--
	if b.pending == 0 && b.idle != nil {
		close(b.idle)
		b.idle = nil
	}
}

// Flush waits for the next idle point, including publishers waiting for space.
// A later burst cannot reopen the channel observed by an earlier waiter.
func (b *AsyncEventBus) Flush(ctx context.Context) error {
	b.mu.Lock()
	if b.pending == 0 {
		b.mu.Unlock()
		return nil
	}
	if b.idle == nil {
		b.idle = make(chan struct{})
	}
	idle := b.idle
	b.mu.Unlock()

	ctx = normalizeContext(ctx)
	select {
	case <-idle:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Close stops admission immediately. After cancellation Close can be retried.
func (b *AsyncEventBus) Close(ctx context.Context) error {
	b.mu.Lock()
	b.closed = true
	b.mu.Unlock()
	if err := b.Flush(ctx); err != nil {
		return err
	}
	b.closeOnce.Do(func() { close(b.queue) })
	return nil
}

func (b *AsyncEventBus) worker() {
	for job := range b.queue {
		b.dispatch(job.ctx, job.event, job.listeners, job.errorHandler)
		b.done()
	}
}

func (b *AsyncEventBus) dispatch(ctx context.Context, event Event, listeners []Listener, handler EventErrorHandler) {
	for _, listener := range listeners {
		func() {
			defer func() {
				if recovered := recover(); recovered != nil && handler != nil {
					handler(ctx, event, ErrEventListenerPanic)
				}
			}()
			if err := listener.Handle(ctx, event); err != nil && handler != nil {
				handler(ctx, event, err)
			}
		}()
	}
}
