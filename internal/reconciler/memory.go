package reconciler

import (
	"context"
	"time"

	"bento/internal/core"
	"bento/internal/reconciler/learn"
)

const (
	memoryKey   = "memory-use" // KV, a learn.Memory
	sampleEvery = time.Minute  // as learn.Memory.Add expects
	memorySaved = 5            // samples between two writes; a restart loses the ones since
)

// loadMemory never keeps Bento from starting: without the record, it learns again.
func (m *Manager) loadMemory(ctx context.Context) {
	known, ok, err := core.LoadKV[learn.Memory](ctx, m.Store, memoryKey)
	if err != nil {
		m.Log.Error("read the measured memory", "error", err)
	}
	if ok {
		m.mu.Lock()
		m.memory = known
		m.mu.Unlock()
	}
}

// watchMemory samples what the containers of every component use.
func (m *Manager) watchMemory(ctx context.Context) {
	t := time.NewTicker(sampleEvery)
	defer t.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.sampleMemory()
		if n%memorySaved != 0 {
			continue
		}
		if err := core.SaveKV(ctx, m.Store, memoryKey, m.memory); err != nil && ctx.Err() == nil {
			m.Log.Error("save the measured memory", "error", err)
		}
	}
}

// sampleMemory leaves out dedicated servers, which count with all they may use.
func (m *Manager) sampleMemory() {
	servers := m.Central().Dependencies
	used := map[string][]int64{}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, h := range m.hosts {
		if !h.Connected || h.lost() {
			continue
		}
		for _, p := range h.projects {
			for _, c := range p.Containers {
				if _, server := servers[c.Service]; !server && c.State == "running" && c.MemoryBytes > 0 {
					used[c.Service] = append(used[c.Service], c.MemoryBytes)
				}
			}
		}
	}
	m.memory.Add(time.Now(), used)
}

// Learned is the memory that a component needs as far as was measured, within
// its hard limit. It is 0 while too little was seen. counts: placement uses it
// instead of the reserve in the config.
func (m *Manager) Learned(component string) (reserve int64, counts bool) {
	cfg := m.Config()
	m.mu.Lock()
	defer m.mu.Unlock()
	reserve = min(m.memory.Reserve(component), cfg.Limit(component).Memory)
	return reserve, reserve > 0 && cfg.Limits.Learns() && !cfg.OwnReserve(component)
}

func (m *Manager) counted(component string) int64 {
	if reserve, counts := m.Learned(component); counts {
		return reserve
	}
	return 0
}
