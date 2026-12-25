package rabbitmq_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"time"

	"bento/internal/driver/drivertest"
)

// amqp is the small part of AMQP 0-9-1 the contract needs, one request at a
// time on one channel. The module has no AMQP client among its dependencies.
type amqp struct {
	conn net.Conn
	r    *bufio.Reader
}

type method struct{ class, id uint16 }

var (
	connStart    = method{10, 10}
	connStartOK  = method{10, 11}
	connTune     = method{10, 30}
	connTuneOK   = method{10, 31}
	connOpen     = method{10, 40}
	connOpenOK   = method{10, 41}
	connClose    = method{10, 50}
	chanOpen     = method{20, 10}
	chanOpenOK   = method{20, 11}
	queueDeclare = method{50, 10}
	queueOK      = method{50, 11}
	basicPublish = method{60, 40}
	basicGet     = method{60, 70}
	basicGetOK   = method{60, 71}
	basicEmpty   = method{60, 72}
	basicNack    = method{60, 120}
	confirm      = method{85, 10}
	confirmOK    = method{85, 11}
	basicAck     = method{60, 80}
)

const (
	frameMethod = 1
	frameHeader = 2
	frameBody   = 3
	frameEnd    = 0xCE
)

func dialAMQP(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error), raw string) (*amqp, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	conn, err := dial(ctx, "tcp", u.Host)
	if err != nil {
		return nil, err
	}
	c := &amqp{conn: conn, r: bufio.NewReader(conn)}
	if err := c.handshake(u); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *amqp) handshake(u *url.URL) error {
	c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.conn.Write([]byte("AMQP\x00\x00\x09\x01")); err != nil {
		return err
	}
	if _, err := c.expect(connStart); err != nil {
		return err
	}
	password, _ := u.User.Password()
	if err := c.send(0, connStartOK, uint32(0), short("PLAIN"), long("\x00"+u.User.Username()+"\x00"+password), short("en_US")); err != nil {
		return err
	}
	if _, err := c.expect(connTune); err != nil {
		return err
	}
	if err := c.send(0, connTuneOK, uint16(1), uint32(131072), uint16(0)); err != nil {
		return err
	}
	if err := c.send(0, connOpen, short(strings.TrimPrefix(u.Path, "/")), short(""), uint8(0)); err != nil {
		return err
	}
	if _, err := c.expect(connOpenOK); err != nil {
		return err
	}
	if err := c.send(1, chanOpen, short("")); err != nil {
		return err
	}
	if _, err := c.expect(chanOpenOK); err != nil {
		return err
	}
	if err := c.send(1, confirm, uint8(0)); err != nil {
		return err
	}
	_, err := c.expect(confirmOK)
	return err
}

func short(s string) []byte { return append([]byte{byte(len(s))}, s...) }
func long(s string) []byte  { return append(binary.BigEndian.AppendUint32(nil, uint32(len(s))), s...) }

func (c *amqp) send(channel uint16, m method, args ...any) error {
	var b bytes.Buffer
	for _, a := range append([]any{m.class, m.id}, args...) {
		if err := binary.Write(&b, binary.BigEndian, a); err != nil {
			return err
		}
	}
	return c.frame(frameMethod, channel, b.Bytes())
}

func (c *amqp) frame(kind byte, channel uint16, payload []byte) error {
	b := binary.BigEndian.AppendUint16([]byte{kind}, channel)
	b = binary.BigEndian.AppendUint32(b, uint32(len(payload)))
	_, err := c.conn.Write(append(append(b, payload...), frameEnd))
	return err
}

func (c *amqp) read() (kind byte, payload []byte, err error) {
	var head [7]byte
	if _, err := io.ReadFull(c.r, head[:]); err != nil {
		return 0, nil, err
	}
	payload = make([]byte, binary.BigEndian.Uint32(head[3:])+1)
	if _, err := io.ReadFull(c.r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload[:len(payload)-1], nil
}

// expect reads one frame and returns which of the wanted methods it holds.
func (c *amqp) expect(want ...method) (method, error) {
	kind, payload, err := c.read()
	if err != nil {
		return method{}, err
	}
	if kind != frameMethod {
		return method{}, fmt.Errorf("unexpected frame type %d", kind)
	}
	got := method{binary.BigEndian.Uint16(payload), binary.BigEndian.Uint16(payload[2:])}
	if slices.Contains(want, got) {
		return got, nil
	}
	if got == connClose {
		return got, fmt.Errorf("broker closed the connection: %q", payload[4:])
	}
	return got, fmt.Errorf("unexpected method %v: %q", got, payload[4:])
}

func (c *amqp) declare(queue string) error {
	const durable = 1 << 1
	if err := c.send(1, queueDeclare, uint16(0), short(queue), uint8(durable), uint32(0)); err != nil {
		return err
	}
	_, err := c.expect(queueOK)
	return err
}

func (c *amqp) Put(_ context.Context, queue, body string) error {
	c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.declare(queue); err != nil {
		return err
	}
	if err := c.send(1, basicPublish, uint16(0), short(""), short(queue), uint8(0)); err != nil {
		return err
	}
	header := binary.BigEndian.AppendUint16(nil, basicPublish.class)
	header = binary.BigEndian.AppendUint16(header, 0)
	header = binary.BigEndian.AppendUint64(header, uint64(len(body)))
	header = binary.BigEndian.AppendUint16(header, 0)
	if err := c.frame(frameHeader, 1, header); err != nil {
		return err
	}
	if err := c.frame(frameBody, 1, []byte(body)); err != nil {
		return err
	}
	_, err := c.expect(basicAck)
	return err
}

func (c *amqp) Get(_ context.Context, queue string) (string, error) {
	c.conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := c.declare(queue); err != nil {
		return "", err
	}
	if err := c.send(1, basicGet, uint16(0), short(queue), uint8(0)); err != nil {
		return "", err
	}
	got, err := c.expect(basicGetOK, basicEmpty)
	if err != nil {
		return "", err
	}
	if got == basicEmpty {
		return "", drivertest.ErrNoKey
	}
	if _, _, err := c.read(); err != nil { // content header
		return "", err
	}
	kind, body, err := c.read()
	if err != nil {
		return "", err
	}
	if kind != frameBody {
		return "", errors.New("message without a body")
	}
	const multiple, requeue = 1 << 0, 1 << 1
	return string(body), c.send(1, basicNack, uint64(0), uint8(multiple|requeue))
}

func (c *amqp) Close() error { return c.conn.Close() }
