package effects

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kart-io/goagent/core/durable"
	"github.com/stretchr/testify/require"
)

var errStoreDown = errors.New("store down")

// losingStore 让指定后缀的锁在 lose 被调用时按租约丢失取消。
// dead 中的锁一拿到就已丢失；broken 中的记录下一次读取失败。
type losingStore struct {
	durable.Store
	suffix string
	lose   chan context.CancelCauseFunc
	dead   atomic.Pointer[string]
	broken atomic.Pointer[string]
}

func (s *losingStore) Load(ctx context.Context, id string) (*durable.Snapshot, error) {
	if broken := s.broken.Load(); broken != nil && *broken == id && s.broken.CompareAndSwap(broken, nil) {
		return nil, errStoreDown
	}
	return s.Store.Load(ctx, id)
}

func (s *losingStore) Lock(ctx context.Context, id string) (context.Context, func() error, error) {
	ctx, unlock, err := s.Store.Lock(ctx, id)
	if dead := s.dead.Load(); err == nil && dead != nil && *dead == id {
		ctx, cancel := context.WithCancelCause(ctx)
		cancel(durable.ErrLeaseLost)
		return ctx, unlock, nil
	}
	if err != nil || s.suffix == "" || !strings.HasSuffix(id, s.suffix) {
		return ctx, unlock, err
	}
	ctx, cancel := context.WithCancelCause(ctx)
	s.lose <- cancel
	return ctx, unlock, nil
}

func TestRunStopsWhenRunLockIsLost(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir()), lose: make(chan context.CancelCauseFunc, 1)}
	var c counter
	queue := newQueue(t, testConfig(store, map[string]Kind{"send": {Run: c.run}}))
	store.suffix = queue.runnerID
	done := make(chan error, 1)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { done <- queue.Run(ctx) }()

	(<-store.lose)(durable.ErrLeaseLost)
	select {
	case err := <-done:
		require.ErrorIs(t, err, durable.ErrLeaseLost)
		require.Equal(t, 1, strings.Count(err.Error(), durable.ErrLeaseLost.Error()), err)
	case <-time.After(5 * time.Second):
		t.Fatal("失去运行锁后队列没有退出")
	}
}

// 失锁或队列内部错误打断的执行结果未知，不能按失败记录后盲目重试。
func TestRunLeavesInterruptedEffectRunning(t *testing.T) {
	for _, tt := range []struct {
		name      string
		interrupt func(*losingStore, *Queue, context.CancelCauseFunc)
		want      error
	}{
		{"失去运行锁", func(_ *losingStore, _ *Queue, lose context.CancelCauseFunc) { lose(durable.ErrLeaseLost) }, durable.ErrLeaseLost},
		{"队列内部错误", func(s *losingStore, q *Queue, _ context.CancelCauseFunc) {
			s.broken.Store(&q.docID)
		}, errStoreDown},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store := &losingStore{Store: newStore(t, t.TempDir()), lose: make(chan context.CancelCauseFunc, 1)}
			started := make(chan struct{})
			queue := newQueue(t, testConfig(store, map[string]Kind{"send": {Run: func(ctx context.Context, _ Effect) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}}}))
			require.NoError(t, queue.Enqueue(context.Background(), Effect{Kind: "send", Key: "1"}))
			store.suffix = queue.runnerID
			done := make(chan error, 1)
			ctx, stop := context.WithCancel(context.Background())
			defer stop()
			go func() { done <- queue.Run(ctx) }()
			lose := <-store.lose
			<-started

			tt.interrupt(store, queue, lose)
			select {
			case err := <-done:
				require.ErrorIs(t, err, tt.want)
			case <-time.After(5 * time.Second):
				t.Fatal("队列没有退出")
			}
			state, err := queue.load(context.Background())
			require.NoError(t, err)
			require.Len(t, state.Records, 1)
			require.Equal(t, StateRunning, state.Records[0].State)
			require.Zero(t, state.Records[0].Failures)
		})
	}
}

func TestCommitReportsLostQueueLock(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir())}
	queue := newQueue(t, testConfig(store, map[string]Kind{"send": {Run: (&counter{}).run}}))
	store.dead.Store(&queue.docID)

	require.ErrorIs(t, queue.Enqueue(context.Background(), Effect{Kind: "send", Key: "1"}), durable.ErrLeaseLost)
}

// 认领时记录锁丢失，错误链里同时有 context.Canceled，不能被当成正常退出。
func TestRunReportsLostRecordLock(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir())}
	queue := newQueue(t, testConfig(store, map[string]Kind{"send": {Run: (&counter{}).run}}))
	require.NoError(t, queue.Enqueue(context.Background(), Effect{Kind: "send", Key: "1"}))
	store.dead.Store(&queue.docID)

	ctx, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	require.ErrorIs(t, queue.Run(ctx), durable.ErrLeaseLost)
}
