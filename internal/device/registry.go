package device

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

// Info describes a known device.
type Info struct {
	DeviceID string `json:"device_id"`
	LastSeen int64  `json:"last_seen"`
	Sessions int    `json:"sessions"`
	LastAddr string `json:"last_addr,omitempty"`
}

// Registry is a small JSON-backed device registry.
type Registry struct {
	path string
	mu   sync.Mutex
	data map[string]*Info
}

func NewRegistry(path string) *Registry {
	r := &Registry{path: path, data: map[string]*Info{}}
	r.load()
	return r
}

func (r *Registry) load() {
	if r.path == "" {
		return
	}
	raw, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	var m map[string]*Info
	if err := json.Unmarshal(raw, &m); err == nil && m != nil {
		r.data = m
	}
}

func (r *Registry) saveLocked() {
	if r.path == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(r.path), 0o755)
	b, err := json.MarshalIndent(r.data, "", "  ")
	if err != nil {
		return
	}
	tmp := r.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err == nil {
		_ = os.Rename(tmp, r.path)
	}
}

// Touch records a device connection.
func (r *Registry) Touch(deviceID, addr string) {
	if deviceID == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	info, ok := r.data[deviceID]
	if !ok {
		info = &Info{DeviceID: deviceID}
		r.data[deviceID] = info
	}
	info.LastSeen = time.Now().UnixMilli()
	info.Sessions++
	if addr != "" {
		info.LastAddr = addr
	}
	r.saveLocked()
}

// List returns known devices sorted by last seen (newest first).
func (r *Registry) List() []Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Info, 0, len(r.data))
	for _, v := range r.data {
		out = append(out, *v)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen > out[j].LastSeen })
	return out
}
