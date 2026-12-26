package background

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

var (
	errStoreDown = errors.New("store down")
	errUnlock    = errors.New("unlock failed")
)

// losingStore 让指定后缀的锁在 lose 被调用时按租约丢失取消。
// dead 中的锁一拿到就已丢失；broken 中的记录下一次读取失败；stuck 前缀的运行锁释放时报错。
type losingStore struct {
	durable.Store
	suffix string
	stuck  string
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
	if err == nil && s.stuck != "" && strings.HasPrefix(id, s.stuck) && strings.HasSuffix(id, "/runner") {
		release := unlock
		unlock = func() error { return errors.Join(release(), errUnlock) }
	}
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

func TestManagerStopsWhenRunLockIsLost(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir()), lose: make(chan context.CancelCauseFunc, 1)}
	m := newManager(t, testConfig(store, (&notices{}).add), nil)
	store.suffix = m.runnerID
	done := make(chan error, 1)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { done <- m.Run(ctx) }()

	(<-store.lose)(durable.ErrLeaseLost)
	select {
	case err := <-done:
		require.ErrorIs(t, err, durable.ErrLeaseLost)
		require.Equal(t, 1, strings.Count(err.Error(), durable.ErrLeaseLost.Error()), err)
	case <-time.After(5 * time.Second):
		t.Fatal("失去运行锁后Manager 没有退出")
	}
}

func TestManagerStopsWhenRecordLockIsLost(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir())}
	m := newManager(t, testConfig(store, (&notices{}).add), func(context.Context, Task) (string, error) { return "ok", nil })
	done := make(chan error, 1)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { done <- m.Run(ctx) }()
	require.NoError(t, m.Ready(ctx))
	store.dead.Store(&m.docID)

	_, err := m.Spawn(ctx, Task{ID: "t", Owner: "o", Runner: "r", Mode: ModeBackground})
	require.ErrorIs(t, err, durable.ErrLeaseLost)
	select {
	case err := <-done:
		require.ErrorIs(t, err, durable.ErrLeaseLost)
		require.Equal(t, 1, strings.Count(err.Error(), durable.ErrLeaseLost.Error()), err)
	case <-time.After(5 * time.Second):
		t.Fatal("失去记录锁后 Manager 没有退出")
	}
}

// 去重失锁错误时不能丢掉队列同时返回的其他错误。
func TestManagerKeepsQueueErrorsWhenRunLockIsLost(t *testing.T) {
	store := &losingStore{Store: newStore(t, t.TempDir()), stuck: "goagent/effects/", lose: make(chan context.CancelCauseFunc, 1)}
	m := newManager(t, testConfig(store, (&notices{}).add), nil)
	store.suffix = m.runnerID
	done := make(chan error, 1)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() { done <- m.Run(ctx) }()
	require.NoError(t, m.Ready(ctx))

	(<-store.lose)(durable.ErrLeaseLost)
	select {
	case err := <-done:
		require.ErrorIs(t, err, durable.ErrLeaseLost)
		require.ErrorIs(t, err, errUnlock)
	case <-time.After(5 * time.Second):
		t.Fatal("失去运行锁后 Manager 没有退出")
	}
}
