package sshsandbox

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/kart-io/goagent-harness/sandbox"
	"golang.org/x/crypto/ssh"
)

// 这里用进程内的 SSH 服务端制造真实 sshd 上难以复现的状态：拒绝会话、迟迟不开会话、握手或保活不应答。
// 文件、实例和隔离的行为由 integration 中连真实 OpenSSH 的 TestSSH* 覆盖。

func serverConfig(t *testing.T) *ssh.ServerConfig {
	t.Helper()
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		t.Fatal(err)
	}
	c := &ssh.ServerConfig{NoClientAuth: true}
	c.AddHostKey(signer)
	return c
}

type testServer struct {
	addr  string
	conns atomic.Int32
}

// startServer 对每个会话请求调用 open。
func startServer(t *testing.T, open func(ssh.NewChannel)) *testServer {
	t.Helper()
	config := serverConfig(t)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	s := &testServer{addr: listener.Addr().String()}
	go func() {
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				_, channels, requests, err := ssh.NewServerConn(raw, config)
				if err != nil {
					return
				}
				s.conns.Add(1)
				go ssh.DiscardRequests(requests)
				for c := range channels {
					go open(c)
				}
			}()
		}
	}()
	return s
}

func (s *testServer) client(t *testing.T) *client {
	t.Helper()
	cfg := validConfig()
	cfg.Addr, cfg.ConnectTimeout = s.addr, 5*time.Second
	c := newClient(cfg)
	t.Cleanup(func() { _ = c.close() })
	return c
}

// serve 接受会话，回显 stdin，以 0 退出。
func serve(c ssh.NewChannel) {
	channel, requests, err := c.Accept()
	if err != nil {
		return
	}
	for r := range requests {
		_ = r.Reply(r.Type == "exec", nil)
		if r.Type == "exec" {
			var in bytes.Buffer
			_, _ = in.ReadFrom(channel)
			_, _ = channel.Write(in.Bytes())
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			_ = channel.Close()
		}
	}
}

func testContext(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// 会话被拒绝时连接上可能还有别的命令在跑，不能换连接；名额要归还。
func TestRejectedSessionKeepsConnection(t *testing.T) {
	var opened atomic.Int32
	s := startServer(t, func(c ssh.NewChannel) {
		if opened.Add(1) <= maxSessions+1 {
			_ = c.Reject(ssh.ResourceShortage, "会话数已满")
			return
		}
		serve(c)
	})
	c := s.client(t)
	ctx := testContext(t, 10*time.Second)
	for range maxSessions + 1 {
		_, _, _, err := c.run(ctx, "true", nil, false)
		var rejected *ssh.OpenChannelError
		if !errors.As(err, &rejected) {
			t.Fatalf("错误 = %v，期望 OpenChannelError", err)
		}
	}
	stdout, _, code, err := c.run(ctx, "cat", []byte("内容"), false)
	if err != nil || code != 0 || string(stdout) != "内容" {
		t.Fatalf("%q %d %v", stdout, code, err)
	}
	if n := s.conns.Load(); n != 1 {
		t.Fatalf("建立了 %d 条连接，期望复用同一条", n)
	}
}

// 并发命令达到上限后，后来的命令排队，并且能被取消；腾出名额后继续。
func TestSessionLimitQueuesCommands(t *testing.T) {
	release := make(chan struct{})
	var open atomic.Int32
	s := startServer(t, func(c ssh.NewChannel) {
		open.Add(1)
		<-release
		serve(c)
	})
	c := s.client(t)
	ctx := testContext(t, 20*time.Second)
	var wg sync.WaitGroup
	for range maxSessions {
		wg.Go(func() {
			if _, _, _, err := c.run(ctx, "true", nil, false); err != nil {
				t.Error(err)
			}
		})
	}
	for deadline := time.Now().Add(10 * time.Second); open.Load() < maxSessions; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("只打开了 %d 个会话", open.Load())
		}
	}
	if _, _, _, err := c.run(testContext(t, 100*time.Millisecond), "true", nil, false); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("错误 = %v，期望排队到超时", err)
	}
	if n := open.Load(); n != maxSessions {
		t.Fatalf("远端收到 %d 个会话请求，超出上限 %d", n, maxSessions)
	}
	close(release)
	wg.Wait()
	if _, _, _, err := c.run(ctx, "true", nil, false); err != nil {
		t.Fatal(err)
	}
}

// 等待打开会话时取消，会话可能随后才打开。它必须被关闭，否则一直占着远端的 MaxSessions，累积后连接再也开不出会话。
func TestCanceledOpenClosesLateSession(t *testing.T) {
	arrived, release, closed := make(chan struct{}), make(chan struct{}), make(chan struct{})
	s := startServer(t, func(c ssh.NewChannel) {
		close(arrived)
		<-release
		_, requests, err := c.Accept()
		if err != nil {
			return
		}
		ssh.DiscardRequests(requests)
		close(closed)
	})
	c := s.client(t)
	ctx, cancel := context.WithCancel(testContext(t, 10*time.Second))
	go func() {
		<-arrived
		cancel()
	}()
	if _, _, _, err := c.run(ctx, "true", nil, false); !errors.Is(err, context.Canceled) {
		t.Fatalf("错误 = %v，期望 Canceled", err)
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(3 * time.Second):
		t.Fatal("取消后才打开的会话没有关闭")
	}
	for deadline := time.Now().Add(3 * time.Second); len(c.slots) != 0; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("还占着 %d 个名额", len(c.slots))
		}
	}
}

// 连上了但不握手的主机不能让调用一直等下去；命令没有发出，分配要能确认没有产生实例。
func TestSilentHandshakeTimesOut(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	cfg := validConfig()
	cfg.Addr, cfg.ConnectTimeout = listener.Addr().String(), 200*time.Millisecond
	p, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Close() }()
	start := time.Now()
	_, err = p.Create(testContext(t, 10*time.Second), sandbox.Request{Scope: "任务"})
	if !errors.Is(err, sandbox.ErrNotCreated) {
		t.Fatalf("错误 = %v，期望 ErrNotCreated", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("用了 %s", elapsed)
	}

	// 端口没有监听时同样能确认。
	_ = listener.Close()
	if _, err = p.Create(testContext(t, 10*time.Second), sandbox.Request{Scope: "任务"}); !errors.Is(err, sandbox.ErrNotCreated) {
		t.Fatalf("错误 = %v，期望 ErrNotCreated", err)
	}
}

func TestClosedClientDoesNotReconnect(t *testing.T) {
	s := startServer(t, serve)
	c := s.client(t)
	ctx := testContext(t, 10*time.Second)
	if _, _, _, err := c.run(ctx, "true", nil, false); err != nil {
		t.Fatal(err)
	}
	if err := c.close(); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := c.run(ctx, "true", nil, false); err == nil {
		t.Fatal("关闭后还能运行命令")
	}
	if n := s.conns.Load(); n != 1 {
		t.Fatalf("关闭后又建立了连接，共 %d 条", n)
	}
}

// asyncConn 让 net.Pipe 的写入不等对端读取：SSH 握手时双方都先写后读，同步的管道会死锁。
type asyncConn struct {
	net.Conn
	out  chan []byte
	done chan struct{}
	once sync.Once
}

func newAsyncConn(c net.Conn) *asyncConn {
	a := &asyncConn{Conn: c, out: make(chan []byte, 256), done: make(chan struct{})}
	go func() {
		for {
			select {
			case b := <-a.out:
				if _, err := c.Write(b); err != nil {
					return
				}
			case <-a.done:
				return
			}
		}
	}()
	return a
}

func (a *asyncConn) Write(b []byte) (int, error) {
	select {
	case a.out <- bytes.Clone(b):
		return len(b), nil
	case <-a.done:
		return 0, net.ErrClosed
	}
}

func (a *asyncConn) Close() error {
	a.once.Do(func() { close(a.done) })
	return a.Conn.Close()
}

// 静默断开的连接没有任何读写错误，只能靠保活发现。用虚拟时钟，不真的等 25 秒。
func TestKeepaliveDropsSilentConnection(t *testing.T) {
	for name, answers := range map[string]bool{"应答": true, "不应答": false} {
		t.Run(name, func(t *testing.T) {
			config := serverConfig(t)
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				local, remote := newAsyncConn(a), newAsyncConn(b)
				defer func() { _ = local.Close(); _ = remote.Close(); synctest.Wait() }()
				go func() {
					_, channels, requests, err := ssh.NewServerConn(remote, config)
					if err != nil {
						t.Error(err)
						return
					}
					go func() {
						for range channels { //nolint:revive // 只为排空
						}
					}()
					if answers {
						ssh.DiscardRequests(requests)
						return
					}
					for range requests { //nolint:revive // 收到但不应答
					}
				}()
				sshConn, channels, requests, err := ssh.NewClientConn(local, "管道", &ssh.ClientConfig{HostKeyCallback: ssh.InsecureIgnoreHostKey()}) //nolint:gosec // 进程内管道
				if err != nil {
					t.Fatal(err)
				}
				conn := ssh.NewClient(sshConn, channels, requests)
				c := newClient(validConfig())
				c.conn = conn
				go c.keepalive(conn)
				current := func() bool {
					synctest.Wait()
					c.mu.Lock()
					defer c.mu.Unlock()
					return c.conn == conn
				}
				time.Sleep(keepaliveInterval + keepaliveTimeout - time.Second)
				if !current() {
					t.Fatal("保活时限之前就断开了")
				}
				time.Sleep(2 * time.Second)
				if current() == !answers {
					t.Fatalf("保活时限之后连接保留 = %v，期望 %v", !answers, answers)
				}
				time.Sleep(10 * keepaliveInterval)
				if current() != answers {
					t.Fatalf("多个周期后连接保留 = %v，期望 %v", !answers, answers)
				}
			})
		})
	}
}
