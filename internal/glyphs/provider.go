package glyphs

import (
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
)

type manifestJSON struct {
	BundleID string                  `json:"bundle_id"`
	Charsets map[string]*charsetJSON `json:"charsets"`
	Profiles []profileJSON           `json:"profiles"`
	Shards   []shardJSON             `json:"shards"`
}

type charsetJSON struct {
	Codepoints []uint32 `json:"codepoints"`
}

type profileJSON struct {
	Size int `json:"size"`
	BPP  int `json:"bpp"`
}

type shardJSON struct {
	ID       string            `json:"id"`
	Ranges   [][2]uint32       `json:"ranges"`
	Profiles map[string]string `json:"profiles"`
}

type profileKey struct {
	size int
	bpp  int
}

type shardCacheKey struct {
	shardID string
	profile string
}

type bundle struct {
	id       string
	rootDir  string
	charsets map[string]map[uint32]struct{}
	profiles map[profileKey]struct{}
	shards   []shardJSON

	mu    sync.Mutex
	fonts map[shardCacheKey]*CbinFont
}

// Provider loads LVGL CBIN v1 glyph bundles described by manifest.json files
// and constructs wire-ready GlyphPush payloads for devices.
type Provider struct {
	bundles        map[string]*bundle
	maxGlyphs      int
	maxBitmapBytes int
	logger         *slog.Logger
}

// NewProvider initializes a Provider from manifest paths. Invalid manifests or
// duplicate bundle_ids are logged as warnings and skipped without failing startup.
func NewProvider(manifestPaths []string, maxGlyphs, maxBitmapBytes int, logger *slog.Logger) *Provider {
	if logger == nil {
		logger = slog.Default()
	}
	if maxGlyphs < 1 || maxGlyphs > 64 {
		maxGlyphs = 64
	}
	if maxBitmapBytes < 1 || maxBitmapBytes > 65536 {
		maxBitmapBytes = 65536
	}
	p := &Provider{
		bundles:        make(map[string]*bundle),
		maxGlyphs:      maxGlyphs,
		maxBitmapBytes: maxBitmapBytes,
		logger:         logger,
	}
	for _, mp := range manifestPaths {
		b, err := loadBundle(mp)
		if err != nil {
			logger.Warn("glyph_push: skipping manifest", "path", mp, "err", err)
			continue
		}
		if _, dup := p.bundles[b.id]; dup {
			logger.Warn("glyph_push: duplicate bundle_id ignored", "bundle", b.id, "path", mp)
			continue
		}
		p.bundles[b.id] = b
	}
	return p
}

func loadBundle(manifestPath string) (*bundle, error) {
	absManifest, err := filepath.Abs(manifestPath)
	if err != nil {
		return nil, fmt.Errorf("resolve manifest path: %w", err)
	}
	raw, err := os.ReadFile(absManifest)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	var m manifestJSON
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if strings.TrimSpace(m.BundleID) == "" {
		return nil, fmt.Errorf("manifest missing bundle_id")
	}
	rootDir, err := filepath.EvalSymlinks(filepath.Dir(absManifest))
	if err != nil {
		return nil, fmt.Errorf("resolve manifest dir: %w", err)
	}
	b := &bundle{
		id:       m.BundleID,
		rootDir:  rootDir,
		charsets: make(map[string]map[uint32]struct{}, len(m.Charsets)),
		profiles: make(map[profileKey]struct{}, len(m.Profiles)),
		shards:   m.Shards,
		fonts:    make(map[shardCacheKey]*CbinFont),
	}
	for name, cs := range m.Charsets {
		if cs == nil {
			continue
		}
		set := make(map[uint32]struct{}, len(cs.Codepoints))
		for _, cp := range cs.Codepoints {
			set[cp] = struct{}{}
		}
		b.charsets[name] = set
	}
	for _, pr := range m.Profiles {
		if pr.Size > 0 && (pr.BPP == 1 || pr.BPP == 4) {
			b.profiles[profileKey{size: pr.Size, bpp: pr.BPP}] = struct{}{}
		}
	}
	return b, nil
}

// Supports reports whether any loaded bundle matches tf.
func (p *Provider) Supports(tf *protocol.TextFont) bool {
	if p == nil || tf == nil {
		return false
	}
	b, ok := p.bundles[tf.Bundle]
	if !ok {
		return false
	}
	if _, ok := b.charsets[tf.Charset]; !ok {
		return false
	}
	_, ok = b.profiles[profileKey{size: tf.Size, bpp: tf.BPP}]
	return ok
}

// BuildPayload returns a GlyphPush payload containing missing glyphs for text,
// or nil when no matching bundle/profile exists or all glyphs are already in charset.
func (p *Provider) BuildPayload(tf *protocol.TextFont, text string) *protocol.GlyphPush {
	if p == nil || tf == nil || text == "" {
		return nil
	}
	b, ok := p.bundles[tf.Bundle]
	if !ok {
		return nil
	}
	charset, ok := b.charsets[tf.Charset]
	if !ok {
		return nil
	}
	if _, ok := b.profiles[profileKey{size: tf.Size, bpp: tf.BPP}]; !ok {
		return nil
	}

	var items []protocol.GlyphItem
	seen := make(map[uint32]struct{})
	totalBytes := 0
	for _, r := range text {
		cp := uint32(r)
		if cp < 0x20 || cp > 0x10FFFF {
			continue
		}
		if _, dup := seen[cp]; dup {
			continue
		}
		if _, builtin := charset[cp]; builtin {
			continue
		}
		seen[cp] = struct{}{}

		font := p.fontFor(b, cp, tf.Size, tf.BPP)
		if font == nil {
			continue
		}
		if font.BPP() != tf.BPP {
			p.logger.Warn("glyph_push: shard bpp mismatch", "bundle", b.id, "expected", tf.BPP, "got", font.BPP())
			continue
		}
		item, nBytes, ok := font.Glyph(cp)
		if !ok {
			continue
		}
		if len(items) >= p.maxGlyphs || totalBytes+nBytes > p.maxBitmapBytes {
			break
		}
		items = append(items, item)
		totalBytes += nBytes
	}
	if len(items) == 0 {
		return nil
	}
	return &protocol.GlyphPush{
		V:      1,
		Bundle: b.id,
		Size:   tf.Size,
		BPP:    tf.BPP,
		Glyphs: items,
	}
}

func (p *Provider) fontFor(b *bundle, cp uint32, size, bpp int) *CbinFont {
	profile := fmt.Sprintf("%d_%d", size, bpp)
	for _, sh := range b.shards {
		if !inRanges(cp, sh.Ranges) {
			continue
		}
		relPath, ok := sh.Profiles[profile]
		if !ok || relPath == "" {
			return nil
		}
		key := shardCacheKey{shardID: sh.ID, profile: profile}
		b.mu.Lock()
		cached, exists := b.fonts[key]
		b.mu.Unlock()
		if exists {
			return cached
		}

		font, err := readShardSafe(b.rootDir, relPath)
		if err != nil {
			p.logger.Warn("glyph_push: failed to load shard", "bundle", b.id, "shard", sh.ID, "err", err)
			b.mu.Lock()
			b.fonts[key] = nil
			b.mu.Unlock()
			return nil
		}
		b.mu.Lock()
		if prev, exists := b.fonts[key]; exists {
			b.mu.Unlock()
			return prev
		}
		b.fonts[key] = font
		b.mu.Unlock()
		return font
	}
	return nil
}

func inRanges(cp uint32, ranges [][2]uint32) bool {
	for _, rg := range ranges {
		if cp >= rg[0] && cp <= rg[1] {
			return true
		}
	}
	return false
}

// readShardSafe opens relPath strictly within rootDir, rejecting absolute paths,
// ".." traversal, and symlink escapes, and enforces MaxShardBytes.
func readShardSafe(rootDir, relPath string) (*CbinFont, error) {
	if filepath.IsAbs(relPath) {
		return nil, fmt.Errorf("absolute shard path rejected")
	}
	cleanRel := filepath.Clean(relPath)
	if cleanRel == "." || cleanRel == ".." || strings.HasPrefix(cleanRel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("shard path escapes manifest root")
	}
	fullPath := filepath.Join(rootDir, cleanRel)
	resolved, err := filepath.EvalSymlinks(fullPath)
	if err != nil {
		return nil, fmt.Errorf("resolve shard: %w", err)
	}
	rel, err := filepath.Rel(rootDir, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("shard symlink escapes manifest root")
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, fmt.Errorf("open manifest root: %w", err)
	}
	defer func() { _ = root.Close() }()
	f, err := root.Open(rel)
	if err != nil {
		return nil, fmt.Errorf("open shard: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat shard: %w", err)
	}
	if info.Size() > MaxShardBytes {
		return nil, fmt.Errorf("shard size %d exceeds limit %d", info.Size(), MaxShardBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, MaxShardBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read shard: %w", err)
	}
	if int64(len(data)) > MaxShardBytes {
		return nil, fmt.Errorf("shard exceeds size limit")
	}
	return ParseCbinFont(data)
}
