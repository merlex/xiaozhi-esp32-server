// Package media provides per-session playback coordination, SSRF validation,
// RadioBrowser lookup, and streaming MP3-to-PCM decoding for online radio.
package media

import (
	"errors"
	"sync"
)

// PlaybackRequest describes a prepared online radio stream for a session turn.
// It holds only plain data (no live HTTP connections or cancel funcs).
type PlaybackRequest struct {
	StationName string
	StreamURL   string
}

// TurnToken uniquely identifies an active turn generation inside a Controller.
// A zero TurnToken is never active.
type TurnToken struct {
	turnID uint64
	gen    uint64
}

// TurnID returns the session turn ID associated with this token.
func (t TurnToken) TurnID() uint64 { return t.turnID }

// Valid reports whether the token is non-zero.
func (t TurnToken) Valid() bool { return t.gen != 0 }

var (
	// ErrStaleToken is returned when an operation references a cancelled, paused, or superseded turn token.
	ErrStaleToken = errors.New("media: stale or inactive turn token")
	// ErrClosed is returned when a Controller has already been closed.
	ErrClosed = errors.New("media: controller closed")
)

// Controller coordinates turn-scoped pending PlaybackRequest ownership for a single session.
// Active HTTP stream cancellation is governed by turnCtx/streamCtx in Session, not inside Controller.
type Controller struct {
	mu          sync.Mutex
	gen         uint64
	active      bool
	activeToken TurnToken
	pending     *PlaybackRequest
	closed      bool
}

// NewController returns a fresh per-session media controller.
func NewController() *Controller {
	return &Controller{}
}

func (c *Controller) isActiveLocked(tok TurnToken) bool {
	return !c.closed && c.active && tok.gen != 0 && c.activeToken == tok
}

// StartTurn starts a new turn generation, discarding any previous pending request.
// Only the session event loop should call StartTurn.
func (c *Controller) StartTurn(turnID uint64) TurnToken {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return TurnToken{}
	}
	c.gen++
	c.active = true
	c.activeToken = TurnToken{turnID: turnID, gen: c.gen}
	c.pending = nil
	return c.activeToken
}

// SetPending stores a prepared PlaybackRequest for token if and only if token is still active.
func (c *Controller) SetPending(token TurnToken, req PlaybackRequest) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return ErrClosed
	}
	if !c.isActiveLocked(token) {
		return ErrStaleToken
	}
	cp := req
	c.pending = &cp
	return nil
}

// TakePending atomically retrieves and clears the pending PlaybackRequest for token.
func (c *Controller) TakePending(token TurnToken) (PlaybackRequest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveLocked(token) || c.pending == nil {
		return PlaybackRequest{}, false
	}
	req := *c.pending
	c.pending = nil
	return req, true
}

// Cancel clears pending and invalidates token if and only if token is still active.
// Returns false for stale, paused, or already-cancelled tokens without affecting any newer turn.
func (c *Controller) Cancel(token TurnToken) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveLocked(token) {
		return false
	}
	c.active = false
	c.pending = nil
	return true
}

// Stop idempotently clears any pending request for token without invalidating token,
// allowing a subsequent play_radio in the same sequential tool round to stage a new station.
func (c *Controller) Stop(token TurnToken) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveLocked(token) {
		return false
	}
	c.pending = nil
	return true
}

// Pause atomically extracts any pending PlaybackRequest and invalidates token.
// Only the session event loop should call Pause when accepting evConfirmPending.
func (c *Controller) Pause(token TurnToken) (PlaybackRequest, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.isActiveLocked(token) {
		return PlaybackRequest{}, false
	}
	c.active = false
	if c.pending == nil {
		return PlaybackRequest{}, false
	}
	req := *c.pending
	c.pending = nil
	return req, true
}

// Close permanently terminates the controller and rejects all subsequent operations.
func (c *Controller) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.active = false
	c.pending = nil
}
