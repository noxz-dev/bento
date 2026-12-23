package auth

import (
	"math"
	"strings"
	"testing"
)

func TestCells(t *testing.T) {
	for _, c := range []struct {
		ready, starting, total int
		want                   string
	}{
		{0, 0, 0, "waiting"},
		{1, 1, 3, "ready starting waiting"},
		{3, 0, 3, "ready ready ready"},
		{1, 0, 20, "starting" + strings.Repeat(" waiting", 4)}, // half a piece
		{19, 1, 20, strings.Repeat("ready ", 4) + "starting"},
		{20, 0, 20, strings.TrimSpace(strings.Repeat("ready ", 5))},
	} {
		if got := strings.Join(Cells(c.ready, c.starting, c.total), " "); got != c.want {
			t.Errorf("%+v: %s", c, got)
		}
	}
}

func TestPiecesFillTheBox(t *testing.T) {
	for n := 1; n <= maxCells; n++ {
		pieces := Progress{Cells: Cells(0, 0, n)}.Pieces()
		if len(pieces) != n {
			t.Fatalf("%d pieces for %d", len(pieces), n)
		}
		right := 0.0
		for i, p := range pieces {
			if p.W < 1 || p.H < 1 || p.X < roomX-0.01 || p.Y < roomY-0.01 || p.X+p.W > roomX+roomW+0.01 || p.Y+p.H > roomY+roomH+0.01 {
				t.Errorf("%d: piece %d is %+v", n, i, p)
			}
			for _, q := range pieces[:i] {
				if p.X < q.X+q.W && q.X < p.X+p.W && p.Y < q.Y+q.H && q.Y < p.Y+p.H {
					t.Errorf("%d: %+v covers %+v", n, p, q)
				}
			}
			right = max(right, p.X+p.W)
		}
		if math.Abs(right-roomX-roomW) > 0.01 {
			t.Errorf("%d: the box ends at %v", n, right)
		}
	}
}
