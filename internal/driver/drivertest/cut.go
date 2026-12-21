package drivertest

import (
	"context"
	"errors"
	"net"
	"sync"
)

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

var errCut = errors.New("connection cut by the test")

// CutAfter returns a dialer whose connections break together after that many
// writes. Trying every number stops a driver at every point of a call.
func CutAfter(dial dialFunc, writes int) dialFunc {
	b := &budget{left: writes}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if b.spent() {
			return nil, errCut
		}
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		b.watch(conn)
		return &cutConn{Conn: conn, budget: b}, nil
	}
}

type budget struct {
	mu    sync.Mutex
	left  int
	conns []net.Conn
}

func (b *budget) spent() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.left <= 0
}

func (b *budget) watch(c net.Conn) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.conns = append(b.conns, c)
}

func (b *budget) take() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left > 0 {
		b.left--
		return true
	}
	for _, c := range b.conns {
		c.Close()
	}
	return false
}

type cutConn struct {
	net.Conn
	budget *budget
}

func (c *cutConn) Write(p []byte) (int, error) {
	if !c.budget.take() {
		return 0, errCut
	}
	return c.Conn.Write(p)
}
