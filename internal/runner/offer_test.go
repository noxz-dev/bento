package runner

import (
	"bufio"
	"context"
	"net"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"bento/internal/core"
	"bento/internal/protocol"
)

// The gate gives up after ten seconds. Until then it has to hear why there is no connection.
func TestTheGateHearsWhyADialFailed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		tunnels := &tunnels{dial: func(ctx context.Context, _ protocol.DialShared) (net.Conn, error) {
			<-ctx.Done()
			return nil, core.Errorf(core.ReasonRunnerUnavailable, "this host is not connected to Bento")
		}}
		gate, c := net.Pipe()
		defer gate.Close()
		go tunnels.connect(t.Context(), c, protocol.DialShared{Name: "postgres", Port: 5432})
		gate.SetReadDeadline(time.Now().Add(10*time.Second - time.Nanosecond))
		if said, err := bufio.NewReader(gate).ReadString('\n'); !strings.Contains(said, "not connected to Bento") {
			t.Errorf("the gate read %q, %v", said, err)
		}
	})
}
