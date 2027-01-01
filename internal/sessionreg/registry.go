package sessionreg

import (
	"sort"
	"sync"
	"time"
)

// Info is a snapshot of an active session.
type Info struct {
	SessionID      string    `json:"session_id"`
	DeviceID       string    `json:"device_id"`
	Transport      string    `json:"transport"`
	State          string    `json:"state"`
	Since          time.Time `json:"since"`
	LastActivity   time.Time `json:"last_activity"`
	Turns          int       `json:"turns"`
	ConfigRevision string    `json:"config_revision,omitempty"`
}

// Registry tracks live sessions for the admin API.
type Registry struct {
	mu sync.Mutex
	m  map[string]*Info
}

func New() *Registry { return &Registry{m: map[string]*Info{}} }

func (r *Registry) Add(sid, deviceID, transport string) {
	r.AddWithRevision(sid, deviceID, transport, "")
}

func (r *Registry) AddWithRevision(sid, deviceID, transport, revision string) {
	now := time.Now()
	r.mu.Lock()
	r.m[sid] = &Info{
		SessionID:      sid,
		DeviceID:       deviceID,
		Transport:      transport,
		State:          "connected",
		Since:          now,
		LastActivity:   now,
		ConfigRevision: revision,
	}
	r.mu.Unlock()
}

func (r *Registry) Update(sid string, fn func(*Info)) {
	r.mu.Lock()
	if i, ok := r.m[sid]; ok {
		fn(i)
	}
	r.mu.Unlock()
}

func (r *Registry) Remove(sid string) {
	r.mu.Lock()
	delete(r.m, sid)
	r.mu.Unlock()
}

func (r *Registry) ByDevice(deviceID string) []Info {
	r.mu.Lock()
	var out []Info
	for _, v := range r.m {
		if v.DeviceID == deviceID {
			out = append(out, *v)
		}
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}

func (r *Registry) List() []Info {
	r.mu.Lock()
	out := make([]Info, 0, len(r.m))
	for _, v := range r.m {
		out = append(out, *v)
	}
	r.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Since.Before(out[j].Since) })
	return out
}
