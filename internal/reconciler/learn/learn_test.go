package learn

import (
	"testing"
	"time"
)

const mib = int64(1) << 20

var noon = time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)

// watch adds one sample a minute.
func watch(m Memory, from time.Time, minutes int, used ...int64) {
	for i := range minutes {
		m.Add(from.Add(time.Duration(i)*time.Minute), map[string][]int64{"api": used})
	}
}

func TestReserve(t *testing.T) {
	for name, tt := range map[string]struct {
		seen func(Memory)
		want int64 // MiB
	}{
		"nothing seen":                 {func(m Memory) {}, 0},
		"an hour is enough":            {func(m Memory) { watch(m, noon, 60, 100*mib) }, 112},
		"less is not":                  {func(m Memory) { watch(m, noon, 59, 100*mib) }, 0},
		"many containers for a moment": {func(m Memory) { watch(m, noon, 5, make([]int64, 100)...) }, 0},
		"an hour over several days":    {func(m Memory) { watch(m, noon, 30, 100*mib); watch(m, noon.AddDate(0, 0, 3), 30, 100*mib) }, 112},
		"a small one":                  {func(m Memory) { watch(m, noon, 60, 3*mib) }, 32},
		"rounded up":                   {func(m Memory) { watch(m, noon, 60, 200*mib) }, 224},
		"a rare peak does not count":   {func(m Memory) { watch(m, noon, 95, 100*mib); watch(m, noon, 5, 900*mib) }, 112},
		"a frequent one does":          {func(m Memory) { watch(m, noon, 94, 100*mib); watch(m, noon, 6, 900*mib) }, 992},
		"every container counts":       {func(m Memory) { watch(m, noon, 60, 100*mib, 300*mib) }, 336},
		"old days are forgotten":       {func(m Memory) { watch(m, noon, 60, 900*mib); watch(m, noon.AddDate(0, 0, 7), 60, 100*mib) }, 112},
		"the last seven days are not":  {func(m Memory) { watch(m, noon, 60, 900*mib); watch(m, noon.AddDate(0, 0, 6), 60, 100*mib) }, 992},
	} {
		t.Run(name, func(t *testing.T) {
			m := Memory{}
			tt.seen(m)
			if got := m.Reserve("api"); got != tt.want*mib {
				t.Errorf("reserves %d MiB, want %d", got/mib, tt.want)
			}
		})
	}
}

func TestAComponentThatIsGoneIsForgotten(t *testing.T) {
	m := Memory{}
	watch(m, noon, 60, 100*mib)
	m.Add(noon.AddDate(0, 0, 7), map[string][]int64{"web": {mib}})
	if len(m) != 1 || m["web"] == nil {
		t.Errorf("kept %v", m)
	}
}
