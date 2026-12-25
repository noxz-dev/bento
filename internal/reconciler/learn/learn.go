// Package learn turns the measured memory of running containers into what
// placement should count for a component.
package learn

import (
	"maps"
	"slices"
	"time"
)

const (
	days   = 7
	step   = 4 << 20 // the memory of a container is kept rounded up to this
	enough = 60      // minutes in which a container ran, before anything is concluded

	lowest = 32 << 20
	round  = 16 << 20
)

// Memory holds what the containers of every component used, per day.
type Memory map[string]map[string]Day

// Day is what was seen of one component between two midnights in UTC.
type Day struct {
	Minutes int           `json:"minutes"` // in which at least one container ran
	Used    map[int64]int `json:"used"`    // samples per amount of memory, in steps
}

// Add takes the memory of every container that runs now, by component. It is
// called once a minute. Days that are too old go, and with their last day the
// components that no longer exist.
func (m Memory) Add(now time.Time, used map[string][]int64) {
	today, oldest := now.UTC().Format(time.DateOnly), now.UTC().AddDate(0, 0, 1-days).Format(time.DateOnly)
	for component, samples := range used {
		if m[component] == nil {
			m[component] = map[string]Day{}
		}
		d := m[component][today]
		if d.Used == nil {
			d.Used = map[int64]int{}
		}
		d.Minutes++
		for _, n := range samples {
			d.Used[(n+step-1)/step]++
		}
		m[component][today] = d
	}
	for component, seen := range m {
		for day := range seen {
			if day < oldest {
				delete(seen, day)
			}
		}
		if len(seen) == 0 {
			delete(m, component)
		}
	}
}

// Reserve is what a component needs: the use that 95 % of the samples stay
// within, and 10 % on top. It is 0 while too little was seen.
func (m Memory) Reserve(component string) int64 {
	minutes, samples, used := 0, 0, map[int64]int{}
	for _, d := range m[component] {
		minutes += d.Minutes
		for size, n := range d.Used {
			used[size] += n
			samples += n
		}
	}
	if minutes < enough {
		return 0
	}
	below := 0
	for _, size := range slices.Sorted(maps.Keys(used)) {
		if below += used[size]; below*100 >= samples*95 {
			need := size * step * 11 / 10
			return max((need+round-1)/round*round, lowest)
		}
	}
	return 0
}
