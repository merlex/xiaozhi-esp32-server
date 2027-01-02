package media

import (
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hajimehoshi/go-mp3"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

// nonSeeker wraps an io.Reader without implementing io.Seeker so go-mp3 decodes
// strictly in streaming mode instead of scanning the entire stream upfront.
type nonSeeker struct{ r io.Reader }

func (n nonSeeker) Read(p []byte) (int, error) { return n.r.Read(p) }

// Preflight validates stream URL reachability, SSRF policy, content type, and initial
// MP3 decoding, then closes the upstream HTTP connection immediately.
func Preflight(ctx context.Context, rawURL string, timeout time.Duration, allowPrivate bool) error {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !isAllowedScheme(u.Scheme) {
		return fmt.Errorf("%w: invalid stream url", ErrSSRFBlocked)
	}
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := NewSafeHTTPClient(timeout, timeout, allowPrivate)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "xiaozhi-go/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("stream preflight: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("stream preflight http %d", resp.StatusCode)
	}
	if ct := strings.ToLower(resp.Header.Get("Content-Type")); ct != "" {
		if strings.Contains(ct, "text/html") || strings.Contains(ct, "application/json") || strings.Contains(ct, "text/plain") {
			return fmt.Errorf("stream preflight unsupported content-type %q", ct)
		}
	}
	dec, err := mp3.NewDecoder(nonSeeker{resp.Body})
	if err != nil {
		return fmt.Errorf("stream preflight mp3 init: %w", err)
	}
	// Read a small initial chunk to confirm valid MP3 frames.
	buf := make([]byte, 4096)
	n, err := dec.Read(buf)
	if n == 0 && err != nil {
		return fmt.Errorf("stream preflight mp3 read: %w", err)
	}
	return nil
}

// StreamPCM opens rawURL using the SSRF-guarded transport (without a total client timeout
// so long radio streams stay open until ctx is cancelled or EOF), decodes MP3 to 16 kHz mono
// PCM with a stateful linear resampler, and delivers exact 960-sample (60 ms) frames to onFrame.
func StreamPCM(ctx context.Context, rawURL string, dialTimeout time.Duration, allowPrivate bool, onFrame func([]int16) bool) error {
	return StreamPCMWithFormat(ctx, rawURL, dialTimeout, allowPrivate, protocol.SampleRate, protocol.SamplesPerFrame, onFrame)
}

// StreamPCMWithFormat streams MP3 decoded and resampled to outSR and delivers exact
// frameSamples-sample frames to onFrame.
func StreamPCMWithFormat(ctx context.Context, rawURL string, dialTimeout time.Duration, allowPrivate bool, outSR, frameSamples int, onFrame func([]int16) bool) error {
	if outSR <= 0 || frameSamples <= 0 {
		return fmt.Errorf("invalid stream format: rate=%d frame=%d", outSR, frameSamples)
	}
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || !isAllowedScheme(u.Scheme) {
		return fmt.Errorf("%w: invalid stream url", ErrSSRFBlocked)
	}
	if dialTimeout <= 0 {
		dialTimeout = 10 * time.Second
	}
	// clientTimeout == 0 so the stream lives as long as ctx.
	client := NewSafeHTTPClient(dialTimeout, 0, allowPrivate)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "xiaozhi-go/0.1")
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("stream open: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("stream http %d", resp.StatusCode)
	}
	dec, err := mp3.NewDecoder(nonSeeker{resp.Body})
	if err != nil {
		return fmt.Errorf("stream mp3 init: %w", err)
	}
	inSR := dec.SampleRate()
	if inSR <= 0 {
		return fmt.Errorf("stream invalid sample rate %d", inSR)
	}
	return decodeAndResample(ctx, dec, inSR, outSR, frameSamples, onFrame)
}

func decodeAndResample(ctx context.Context, r io.Reader, inSR, outSR, frameSamples int, onFrame func([]int16) bool) error {
	// go-mp3 always outputs 16-bit LE stereo (4 bytes per sample frame).
	raw := make([]byte, 4096)
	var leftover []byte
	ratio := float64(inSR) / float64(outSR)
	var pos float64
	var prevSample float64
	hasPrev := false
	frame := make([]int16, 0, frameSamples)

	emit := func(s int16) bool {
		frame = append(frame, s)
		if len(frame) < frameSamples {
			return true
		}
		out := make([]int16, frameSamples)
		copy(out, frame)
		frame = frame[:0]
		return onFrame(out)
	}

	var mono []float64
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		n, err := r.Read(raw)
		if n > 0 {
			data := raw[:n]
			if len(leftover) > 0 {
				combined := make([]byte, len(leftover)+len(data))
				copy(combined, leftover)
				copy(combined[len(leftover):], data)
				data = combined
				leftover = nil
			}
			full := (len(data) / 4) * 4
			if full < len(data) {
				leftover = append([]byte(nil), data[full:]...)
			}
			samples := full / 4
			mono = mono[:0]
			if cap(mono) < samples+1 {
				mono = make([]float64, 0, samples+1)
			}
			if hasPrev {
				mono = append(mono, prevSample)
			}
			for i := 0; i < samples; i++ {
				off := i * 4
				l := int32(int16(binary.LittleEndian.Uint16(data[off : off+2])))
				rr := int32(int16(binary.LittleEndian.Uint16(data[off+2 : off+4])))
				mono = append(mono, float64(l+rr)*0.5)
			}
			if len(mono) >= 2 {
				limit := float64(len(mono) - 1)
				for pos < limit {
					idx := int(pos)
					frac := pos - float64(idx)
					v := mono[idx]*(1-frac) + mono[idx+1]*frac
					if v > 32767 {
						v = 32767
					} else if v < -32768 {
						v = -32768
					}
					if !emit(int16(v)) {
						return nil
					}
					pos += ratio
				}
				pos -= limit
				prevSample = mono[len(mono)-1]
				hasPrev = true
			} else if len(mono) == 1 {
				prevSample = mono[0]
				hasPrev = true
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("stream read: %w", err)
		}
	}
}
