package gate

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// On a host without the shared servers the gate has no way to them. The runner
// there has one, its connection to the control service, but listens on nothing.
// So it connects to the gate and leaves the connection parked: the gate takes one
// for each connection it needs, says where it should lead, and the runner parks
// another.
//
//	runner: TUNNEL <key>      gate: OK
//	... until the gate needs it ...
//	gate: DIAL <name> <port>  runner: OK, or ERR <message>
//
// After the last OK bytes go both ways. Services inside the environment reach
// the same port of the gate, so the key keeps them from posing as the runner.

// maxParked bounds what waits. A runner parks fewer.
const maxParked = 16

type tunnel struct {
	key    string
	parked chan *parkedConn
}

// parkedConn ends the handler that accepted it when it is closed.
type parkedConn struct {
	net.Conn
	once sync.Once
	done chan struct{}
}

func (c *parkedConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.Conn.Close()
}

func (c *parkedConn) CloseWrite() error {
	if hc, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return hc.CloseWrite()
	}
	return c.Close()
}

func newTunnel(key string) *tunnel {
	return &tunnel{key: key, parked: make(chan *parkedConn, maxParked)}
}

// park keeps a connection of the runner until it is used up or ctx ends.
func (t *tunnel) park(ctx context.Context, conn net.Conn, key string) {
	if t.key == "" || subtle.ConstantTimeCompare([]byte(key), []byte(t.key)) != 1 {
		io.WriteString(conn, "ERR the key is wrong\n")
		return
	}
	if _, err := io.WriteString(conn, "OK\n"); err != nil {
		return
	}
	c := &parkedConn{Conn: conn, done: make(chan struct{})}
	for {
		select {
		case t.parked <- c:
		default:
			// The oldest ones belong to a runner that has restarted since.
			select {
			case old := <-t.parked:
				old.Close()
			default:
			}
			continue
		}
		break
	}
	select {
	case <-c.done:
	case <-ctx.Done():
	}
}

// dial connects to a shared server or service by the name it has inside.
func (t *tunnel) dial(ctx context.Context, name string, port int) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, dialTimeout)
	defer cancel()
	for {
		var c *parkedConn
		select {
		case c = <-t.parked:
		case <-ctx.Done():
			return nil, errors.New("the runner of this host offers no connection to the shared servers")
		}
		err := ask(ctx, c, fmt.Sprintf("DIAL %s %d\n", name, port))
		if err == nil {
			return c, nil
		}
		c.Close()
		if _, refused := errors.AsType[*ConnectError](err); refused {
			return nil, err
		}
		// Parked by a runner that is gone. The next one may be newer.
	}
}

func ask(ctx context.Context, c net.Conn, line string) error {
	stop := context.AfterFunc(ctx, func() { c.Close() })
	_, err := io.WriteString(c, line)
	if err == nil {
		err = answer(c)
	}
	if !stop() && err == nil {
		err = ctx.Err()
	}
	return err
}

// Dial is what a gate asks its runner for.
type Dial struct {
	Name string
	Port int
}

// Park offers the gate at the other end of c a connection. It returns when the
// gate wants to use it. The caller then answers with Accept or Refuse.
func Park(c net.Conn, key string) (Dial, error) {
	c.SetDeadline(time.Now().Add(dialTimeout))
	if _, err := io.WriteString(c, "TUNNEL "+key+"\n"); err != nil {
		return Dial{}, err
	}
	if err := answer(c); err != nil {
		return Dial{}, err
	}
	c.SetDeadline(time.Time{})
	line, err := readLine(c)
	if err != nil {
		return Dial{}, err
	}
	f := strings.Fields(line)
	if len(f) != 3 || f[0] != "DIAL" {
		return Dial{}, fmt.Errorf("gate sent %q", line)
	}
	port, err := strconv.Atoi(f[2])
	return Dial{f[1], port}, err
}

func Accept(c net.Conn) error {
	_, err := io.WriteString(c, "OK\n")
	return err
}

func Refuse(c net.Conn, reason error) {
	fmt.Fprintf(c, "ERR %s\n", oneLine(reason))
}

// oneLine keeps a message within what readLine takes.
func oneLine(err error) string {
	s := strings.ReplaceAll(err.Error(), "\n", " ")
	return s[:min(len(s), 900)]
}
