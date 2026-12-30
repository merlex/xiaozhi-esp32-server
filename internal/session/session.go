// Package session implements the per-device voice session state machine.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/merlex/xiaozhi-esp32-server/internal/asr"
	"github.com/merlex/xiaozhi-esp32-server/internal/audio"
	"github.com/merlex/xiaozhi-esp32-server/internal/config"
	"github.com/merlex/xiaozhi-esp32-server/internal/dialog"
	"github.com/merlex/xiaozhi-esp32-server/internal/llm"
	"github.com/merlex/xiaozhi-esp32-server/internal/metrics"
	"github.com/merlex/xiaozhi-esp32-server/internal/protocol"
	"github.com/merlex/xiaozhi-esp32-server/internal/sessionreg"
	"github.com/merlex/xiaozhi-esp32-server/internal/tts"
	"github.com/merlex/xiaozhi-esp32-server/internal/vad"
)

// Output is the transport-specific outbound channel of a session.
type Output interface {
	SendJSON(ctx context.Context, v any) error
	SendWire(ctx context.Context, data []byte) error
	Close() error
	Transport() string
}

// TransportHello describes transport-specific hello reply pieces.
type TransportHello struct {
	Transport      string // "websocket" | "udp"
	UDP            *protocol.UDPInfo
	Probe          bool
	AllowedFormats []string
}

// Options configures a Session.
type Options struct {
	SessionID  string
	DeviceID   string
	ClientAddr string
	Cfg        *config.Config
	Output     Output
	Hello      TransportHello
	ASR        asr.Recognizer
	LLM        llm.Chatter
	TTS        tts.Synthesizer
	History    *dialog.Store
	Registry   *sessionreg.Registry
	Metrics    *metrics.Metrics
	Logger     *slog.Logger
	OnClose    func(sessionID string)
}

type eventKind int

const (
	evJSON eventKind = iota
	evAudio
	evAudioStarted
	evTurnFinished
	evASRResult
)

type event struct {
	kind   eventKind
	data   []byte
	turnID uint64
	text   string
	epoch  uint64
	err    error
}

type audioFrame struct {
	turnID uint64
	data   []byte
	done   func()
}

const (
	eventsBuf = 256
	audioBuf  = 128
	outBuf    = 32
)

// Session is a single device connection.
type Session struct {
	opts   Options
	cfg    *config.Config
	logger *slog.Logger

	events   chan event
	outQueue chan audioFrame

	connCtx    context.Context
	connCancel context.CancelFunc

	currentTurnID atomic.Uint64

	// event-loop-owned state
	nextTurnID        uint64
	lastPlayingTurnID uint64
	turnCancel        context.CancelFunc
	helloDone         bool
	wireFormat        string
	decoder           audio.Decoder
	vad               vad.VAD
	listenMode        string
	manualMode        bool
	asrEpoch          uint64
	preRoll           [][]int16
	utterance         []int16
	speechActive      bool
	voicedRun         int
	silentRun         int
	history           []dialog.Message
	lastActivity      time.Time
	closing           bool

	wg sync.WaitGroup
}

// New creates a session.
func New(opts Options) *Session {
	s := &Session{
		opts:         opts,
		cfg:          opts.Cfg,
		logger:       opts.Logger,
		events:       make(chan event, eventsBuf),
		outQueue:     make(chan audioFrame, outBuf),
		listenMode:   "auto",
		lastActivity: time.Now(),
	}
	if s.logger == nil {
		s.logger = slog.Default()
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.ActiveSessions.Add(1)
		s.opts.Metrics.TotalSessions.Add(1)
	}
	if s.opts.History != nil {
		loaded := s.opts.History.Load(s.opts.DeviceID)
		s.history = dialog.Window(loaded, s.cfg.Chat.MaxHistoryMessages, s.cfg.Chat.MaxHistoryChars)
	}
	return s
}

// EnqueueJSON delivers an inbound control message (non-blocking).
func (s *Session) EnqueueJSON(data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	select {
	case s.events <- event{kind: evJSON, data: cp}:
	default:
		if s.opts.Metrics != nil {
			s.opts.Metrics.DroppedFrames.Add(1)
		}
	}
}

// EnqueueAudio delivers an inbound binary audio frame (non-blocking).
func (s *Session) EnqueueAudio(data []byte) {
	cp := make([]byte, len(data))
	copy(cp, data)
	select {
	case s.events <- event{kind: evAudio, data: cp}:
	default:
		if s.opts.Metrics != nil {
			s.opts.Metrics.DroppedFrames.Add(1)
		}
	}
}

// Run executes the event loop until the connection closes or ctx is cancelled.
func (s *Session) Run(ctx context.Context) {
	s.connCtx, s.connCancel = context.WithCancel(ctx)
	defer s.cleanup()

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.audioSender()
	}()

	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-s.connCtx.Done():
			return
		case <-ticker.C:
			if s.closing {
				return
			}
			if idle := s.cfg.Chat.IdleTimeout.D(); idle > 0 && s.currentTurnID.Load() == 0 && time.Since(s.lastActivity) > idle {
				s.logger.Info("session idle timeout", "session_id", s.opts.SessionID, "device_id", s.opts.DeviceID)
				return
			}
		case ev := <-s.events:
			s.handleEvent(ev)
			if s.closing {
				return
			}
		}
	}
}

func (s *Session) cleanup() {
	if s.connCancel != nil {
		s.connCancel()
	}
	if s.turnCancel != nil {
		s.turnCancel()
		s.turnCancel = nil
	}
	// Release any frames blocked on done callbacks.
	for {
		select {
		case f := <-s.outQueue:
			f.done()
		default:
			goto drained
		}
	}
drained:
	done := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		s.logger.Warn("session cleanup timeout", "session_id", s.opts.SessionID)
	}
	if s.opts.Output != nil {
		_ = s.opts.Output.Close()
	}
	if s.opts.Registry != nil {
		s.opts.Registry.Remove(s.opts.SessionID)
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.ActiveSessions.Add(-1)
	}
	if s.opts.OnClose != nil {
		s.opts.OnClose(s.opts.SessionID)
	}
}

func (s *Session) touch() {
	s.lastActivity = time.Now()
	if s.opts.Registry != nil {
		s.opts.Registry.Update(s.opts.SessionID, func(i *sessionreg.Info) { i.LastActivity = time.Now() })
	}
}

func (s *Session) setState(state string) {
	if s.opts.Registry != nil {
		s.opts.Registry.Update(s.opts.SessionID, func(i *sessionreg.Info) { i.State = state })
	}
}

func (s *Session) sendJSON(v any) error {
	ctx, cancel := context.WithTimeout(s.connCtx, 5*time.Second)
	defer cancel()
	if err := s.opts.Output.SendJSON(ctx, v); err != nil {
		s.logger.Debug("send json failed", "session_id", s.opts.SessionID, "err", err)
		return err
	}
	return nil
}

func (s *Session) handleEvent(ev event) {
	switch ev.kind {
	case evJSON:
		s.handleJSON(ev.data)
	case evAudio:
		s.handleAudio(ev.data)
	case evAudioStarted:
		s.handleAudioStarted(ev.turnID)
	case evTurnFinished:
		s.handleTurnFinished(ev.turnID, ev.text)
	case evASRResult:
		s.handleASRResult(ev)
	}
}

func (s *Session) handleJSON(data []byte) {
	if len(data) > protocol.MaxJSONBytes {
		s.logger.Debug("json message too large", "session_id", s.opts.SessionID, "size", len(data))
		return
	}
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &head); err != nil {
		s.logger.Debug("bad json message", "session_id", s.opts.SessionID, "err", err)
		return
	}
	if !s.helloDone {
		if head.Type != "hello" {
			s.logger.Debug("message before hello ignored", "session_id", s.opts.SessionID, "type", head.Type)
			return
		}
		s.handleHello(data)
		return
	}
	s.touch()
	switch head.Type {
	case "listen":
		var m protocol.ListenMessage
		if err := json.Unmarshal(data, &m); err == nil {
			s.handleListen(&m)
		}
	case "abort":
		s.handleAbort()
	case "ping":
		_ = s.sendJSON(protocol.PongMessage{Type: "pong", Timestamp: time.Now().Format("2006-01-02 15:04:05")})
	case "goodbye":
		s.closing = true
	case "hello":
		// duplicate hello after handshake: ignore
	default:
		s.logger.Debug("unknown message type", "session_id", s.opts.SessionID, "type", head.Type)
	}
}

func (s *Session) handleHello(data []byte) {
	h, err := protocol.ParseHello(data)
	if err != nil {
		s.logger.Warn("invalid hello", "session_id", s.opts.SessionID, "err", err)
		return
	}
	format := "opus"
	if h.AudioParams != nil && strings.TrimSpace(h.AudioParams.Format) != "" {
		format = strings.ToLower(strings.TrimSpace(h.AudioParams.Format))
	}
	allowed := format == "opus"
	if s.opts.Hello.Transport == "websocket" && format == "pcm" {
		allowed = true
	}
	if !allowed {
		_ = s.sendJSON(protocol.ErrorMessage{Type: "error", Message: fmt.Sprintf("unsupported audio format %q", format)})
		s.closing = true
		return
	}
	s.wireFormat = format
	s.helloDone = true
	if format == "opus" {
		dec, err := audio.NewOpusDecoder()
		if err != nil {
			s.logger.Error("init opus decoder", "err", err)
			s.closing = true
			return
		}
		s.decoder = dec
	}
	s.vad = vad.NewEnergyVAD(s.cfg.VAD.Energy.Threshold)

	version := protocol.WSHelloVersion
	if s.opts.Hello.Transport == "udp" {
		version = protocol.MQTTHelloVersion
	}
	reply := protocol.Hello{
		Type:        "hello",
		Version:     version,
		Transport:   s.opts.Hello.Transport,
		SessionID:   s.opts.SessionID,
		AudioParams: protocol.DefaultAudioParams(format),
	}
	if s.opts.Hello.Transport == "udp" {
		reply.UDP = s.opts.Hello.UDP
		if s.opts.Hello.Probe {
			reply.Features = json.RawMessage(`{"udp_probe":true}`)
		}
	}
	if err := s.sendJSON(reply); err != nil {
		s.logger.Warn("send hello failed", "session_id", s.opts.SessionID, "err", err)
	}
	s.setState("listening")
	s.touch()
}

func (s *Session) handleListen(m *protocol.ListenMessage) {
	if m.Mode != "" {
		s.listenMode = m.Mode
		s.manualMode = m.Mode == "manual"
	}
	switch m.State {
	case "start":
		s.resetAudioState()
		s.asrEpoch++
		s.setState("listening")
	case "stop":
		if !s.helloDone {
			return
		}
		if s.speechActive || len(s.utterance) > 0 {
			s.finishUtterance()
		}
	case "detect":
		s.resetAudioState()
		s.asrEpoch++
		if text := strings.TrimSpace(m.Text); text != "" {
			s.handleUserText(text)
		}
	}
}

func (s *Session) resetAudioState() {
	s.preRoll = nil
	s.utterance = nil
	s.speechActive = false
	s.voicedRun = 0
	s.silentRun = 0
}

func (s *Session) handleAudio(data []byte) {
	if !s.helloDone {
		return
	}
	s.touch()
	if s.wireFormat == "pcm" {
		if len(data) > protocol.PCMMaxFrameBytes {
			s.logger.Debug("pcm frame too large, dropped", "session_id", s.opts.SessionID, "size", len(data))
			if s.opts.Metrics != nil {
				s.opts.Metrics.DroppedFrames.Add(1)
			}
			return
		}
		if len(data)%2 == 1 {
			data = data[:len(data)-1]
		}
		if len(data) == 0 {
			return
		}
		s.processPCM(audio.BytesToInt16(data))
		return
	}
	if len(data) > protocol.OpusMaxFrameBytes {
		s.logger.Debug("opus frame too large, dropped", "session_id", s.opts.SessionID, "size", len(data))
		if s.opts.Metrics != nil {
			s.opts.Metrics.DroppedFrames.Add(1)
		}
		return
	}
	pcm, err := s.decoder.Decode(data)
	if err != nil {
		s.logger.Debug("opus decode failed", "session_id", s.opts.SessionID, "err", err)
		if s.opts.Metrics != nil {
			s.opts.Metrics.DroppedFrames.Add(1)
		}
		return
	}
	s.processPCM(pcm)
}

const maxManualSamples = 30 * 16000

func (s *Session) processPCM(pcm []int16) {
	if len(pcm) == 0 {
		return
	}
	if s.manualMode {
		if len(s.utterance) < maxManualSamples {
			s.utterance = append(s.utterance, pcm...)
		}
		return
	}
	e := s.cfg.VAD.Energy
	speech := s.vad.IsSpeech(pcm)
	if !s.speechActive {
		s.preRoll = append(s.preRoll, pcm)
		if len(s.preRoll) > e.PreRollFrames+1 {
			s.preRoll = s.preRoll[len(s.preRoll)-(e.PreRollFrames+1):]
		}
		if speech {
			s.voicedRun++
			if s.voicedRun >= e.SpeechFrames {
				s.speechActive = true
				s.utterance = s.utterance[:0]
				for _, f := range s.preRoll {
					s.utterance = append(s.utterance, f...)
				}
				s.preRoll = nil
				s.voicedRun = 0
				s.silentRun = 0
			}
		} else {
			s.voicedRun = 0
		}
		return
	}
	s.utterance = append(s.utterance, pcm...)
	if speech {
		s.silentRun = 0
		return
	}
	s.silentRun++
	if s.silentRun >= e.SilenceFrames {
		s.finishUtterance()
	}
}

func (s *Session) finishUtterance() {
	pcm := append([]int16(nil), s.utterance...)
	s.resetAudioState()
	minSamples := s.cfg.VAD.Energy.MinUtteranceMs * protocol.SampleRate / 1000
	if len(pcm) < minSamples {
		return
	}
	s.startASR(pcm, s.asrEpoch)
}

func (s *Session) startASR(pcm []int16, epoch uint64) {
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		timeout := s.cfg.Chat.ASRTimeout.D()
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		ctx, cancel := context.WithTimeout(s.connCtx, timeout)
		defer cancel()
		start := time.Now()
		text, err := s.opts.ASR.Transcribe(ctx, pcm, protocol.SampleRate)
		if s.opts.Metrics != nil {
			s.opts.Metrics.Observe("asr", time.Since(start))
		}
		select {
		case s.events <- event{kind: evASRResult, text: text, err: err, epoch: epoch}:
		case <-s.connCtx.Done():
		}
	}()
}

func (s *Session) handleASRResult(ev event) {
	if ev.epoch != s.asrEpoch {
		return
	}
	if ev.err != nil {
		if errors.Is(ev.err, context.Canceled) || errors.Is(ev.err, context.DeadlineExceeded) {
			if s.connCtx.Err() != nil {
				return
			}
		}
		s.logger.Warn("asr failed", "session_id", s.opts.SessionID, "device_id", s.opts.DeviceID, "err", ev.err)
		if s.opts.Metrics != nil {
			s.opts.Metrics.Errors.Add(1)
		}
		return
	}
	text := strings.TrimSpace(ev.text)
	if text == "" {
		return
	}
	s.handleUserText(text)
}

func (s *Session) handleUserText(text string) {
	if s.currentTurnID.Load() != 0 {
		if s.cfg.Chat.BargeIn == "asr" && s.listenMode != "manual" {
			s.logger.Info("asr barge-in", "session_id", s.opts.SessionID, "device_id", s.opts.DeviceID)
			s.abortCurrent()
		} else {
			s.logger.Debug("utterance ignored during active turn", "session_id", s.opts.SessionID, "mode", s.listenMode, "barge_in", s.cfg.Chat.BargeIn)
			return
		}
	}
	s.startTurn(text)
}

func (s *Session) buildLLMMessages() []llm.Message {
	msgs := make([]llm.Message, 0, len(s.history)+1)
	if sp := strings.TrimSpace(s.cfg.Chat.SystemPrompt); sp != "" {
		msgs = append(msgs, llm.Message{Role: "system", Content: sp})
	}
	win := dialog.Window(s.history, s.cfg.Chat.MaxHistoryMessages, s.cfg.Chat.MaxHistoryChars)
	for _, m := range win {
		msgs = append(msgs, llm.Message{Role: m.Role, Content: m.Content})
	}
	return msgs
}

func (s *Session) startTurn(text string) {
	s.nextTurnID++
	turnID := s.nextTurnID
	s.currentTurnID.Store(turnID)
	turnCtx, cancel := context.WithCancel(s.connCtx)
	s.turnCancel = cancel

	s.history = append(s.history, dialog.Message{Role: "user", Content: text, TS: time.Now().UnixMilli()})
	if s.opts.History != nil {
		msg := dialog.Message{Role: "user", Content: text, TS: time.Now().UnixMilli()}
		deviceID := s.opts.DeviceID
		go func() {
			if err := s.opts.History.Append(deviceID, msg); err != nil {
				s.logger.Warn("history append failed", "device_id", deviceID, "err", err)
			}
		}()
	}
	if s.opts.Metrics != nil {
		s.opts.Metrics.Turns.Add(1)
	}
	s.setState("thinking")
	_ = s.sendJSON(protocol.STTMessage{Type: "stt", Text: text, SessionID: s.opts.SessionID})
	// The xiaozhi-esp32 firmware only accepts TTS audio frames while it is in the
	// speaking state, which is entered on {"type":"tts","state":"start"}.
	// Upstream sends it right after the stt message.
	_ = s.sendJSON(protocol.TTSMessage{Type: "tts", State: "start", SessionID: s.opts.SessionID})

	msgs := s.buildLLMMessages()
	format := s.wireFormat
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.runTurn(turnCtx, turnID, msgs, format)
	}()
}

// runTurn executes the LLM -> sentence split -> TTS -> wire encode pipeline for one turn.
func (s *Session) runTurn(ctx context.Context, turnID uint64, msgs []llm.Message, format string) {
	type llmResult struct {
		full string
		err  error
	}
	resCh := make(chan llmResult, 1)
	sentenceCh := make(chan string, 16)

	go func() {
		splitter := dialog.NewSplitter()
		full, err := s.opts.LLM.Stream(ctx, msgs, func(delta string) {
			for _, sent := range splitter.Feed(delta) {
				if sent == "" {
					continue
				}
				select {
				case sentenceCh <- sent:
				case <-ctx.Done():
					return
				}
			}
		})
		if rem := splitter.Flush(); rem != "" {
			select {
			case sentenceCh <- rem:
			case <-ctx.Done():
			}
		}
		resCh <- llmResult{full: full, err: err}
		close(sentenceCh)
	}()

	var encoder audio.Encoder
	if format == "opus" {
		enc, err := audio.NewOpusEncoder()
		if err != nil {
			s.logger.Error("init opus encoder", "err", err)
			return
		}
		encoder = enc
	}

	var audioWG sync.WaitGroup
	audioStarted := false
	ttsTimeout := s.cfg.Chat.TTSTimeout.D()
	if ttsTimeout <= 0 {
		ttsTimeout = 30 * time.Second
	}

	enqueueFrame := func(data []byte) bool {
		audioWG.Add(1)
		f := audioFrame{turnID: turnID, data: data, done: audioWG.Done}
		select {
		case s.outQueue <- f:
			return true
		case <-ctx.Done():
			audioWG.Done()
			return false
		}
	}

	for sentence := range sentenceCh {
		if ctx.Err() != nil {
			break
		}
		sentence = strings.TrimSpace(sentence)
		if sentence == "" {
			continue
		}
		// Strip emoji, markdown and stage directions before synthesis and display
		// (disable with chat.clean_tts_text: false).
		speakText := sentence
		if s.cfg.Chat.CleanTTSText {
			speakText = dialog.CleanForTTS(sentence)
		}
		if speakText == "" {
			s.logger.Debug("skipping non-speakable sentence", "session_id", s.opts.SessionID, "turn", turnID)
			continue
		}
		tctx, cancel := context.WithTimeout(ctx, ttsTimeout)
		start := time.Now()
		res, err := s.opts.TTS.Synthesize(tctx, speakText)
		cancel()
		if s.opts.Metrics != nil {
			s.opts.Metrics.Observe("tts", time.Since(start))
		}
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			s.logger.Warn("tts failed", "session_id", s.opts.SessionID, "turn", turnID, "err", err)
			if s.opts.Metrics != nil {
				s.opts.Metrics.Errors.Add(1)
			}
			continue
		}
		if len(res.PCM) == 0 {
			continue
		}
		pcm := res.PCM
		if res.SampleRate != protocol.SampleRate {
			pcm = audio.Resample(pcm, res.SampleRate, protocol.SampleRate)
		}
		if len(pcm) == 0 {
			continue
		}
		// Pad to a whole number of 60ms frames.
		if rem := len(pcm) % protocol.SamplesPerFrame; rem != 0 {
			padded := make([]int16, len(pcm)+(protocol.SamplesPerFrame-rem))
			copy(padded, pcm)
			pcm = padded
		}
		if !audioStarted {
			select {
			case s.events <- event{kind: evAudioStarted, turnID: turnID}:
			case <-ctx.Done():
				audioWG.Wait()
				return
			}
			audioStarted = true
		}
		_ = s.sendJSON(protocol.TTSMessage{Type: "tts", State: "sentence_start", SessionID: s.opts.SessionID, Text: speakText})
		for i := 0; i+protocol.SamplesPerFrame <= len(pcm); i += protocol.SamplesPerFrame {
			if ctx.Err() != nil {
				break
			}
			frame := pcm[i : i+protocol.SamplesPerFrame]
			var wire []byte
			if format == "opus" {
				b, err := encoder.Encode(frame)
				if err != nil {
					s.logger.Debug("opus encode failed", "err", err)
					continue
				}
				wire = b
			} else {
				wire = audio.Int16ToBytes(frame)
			}
			if !enqueueFrame(wire) {
				break
			}
		}
		if ctx.Err() != nil {
			break
		}
	}

	// Wait for all queued audio frames to be sent or dropped.
	audioWG.Wait()

	// Collect LLM result (goroutine closes sentenceCh after sending resCh).
	var res llmResult
	select {
	case res = <-resCh:
	case <-time.After(2 * time.Second):
		return
	}
	if res.err != nil && ctx.Err() == nil {
		s.logger.Warn("llm failed", "session_id", s.opts.SessionID, "turn", turnID, "err", res.err)
		if s.opts.Metrics != nil {
			s.opts.Metrics.Errors.Add(1)
		}
	}
	if ctx.Err() != nil {
		return
	}
	reply := strings.TrimSpace(res.full)
	select {
	case s.events <- event{kind: evTurnFinished, turnID: turnID, text: reply}:
	case <-s.connCtx.Done():
	}
}

func (s *Session) handleAudioStarted(turnID uint64) {
	if turnID == s.currentTurnID.Load() {
		s.lastPlayingTurnID = turnID
		s.setState("speaking")
	}
}

func (s *Session) handleTurnFinished(turnID uint64, text string) {
	if turnID != s.currentTurnID.Load() {
		return
	}
	_ = s.sendJSON(protocol.TTSMessage{Type: "tts", State: "stop", SessionID: s.opts.SessionID})
	// Keep the dialogue history speakable too: emoji/markdown would otherwise
	// bias the LLM toward the same style in later turns.
	reply := text
	if s.cfg.Chat.CleanTTSText {
		reply = dialog.CleanForTTS(text)
	}
	if reply != "" {
		s.history = append(s.history, dialog.Message{Role: "assistant", Content: reply, TS: time.Now().UnixMilli()})
		if s.opts.History != nil {
			msg := dialog.Message{Role: "assistant", Content: reply, TS: time.Now().UnixMilli()}
			deviceID := s.opts.DeviceID
			go func() {
				if err := s.opts.History.Append(deviceID, msg); err != nil {
					s.logger.Warn("history append failed", "device_id", deviceID, "err", err)
				}
			}()
		}
	}
	if s.turnCancel != nil {
		s.turnCancel()
		s.turnCancel = nil
	}
	s.currentTurnID.Store(0)
	s.setState("listening")
}

// handleAbort implements the upstream device-abort heuristic (abortHandle.py:15-20):
// if lastPlayingTurnID is set and differs from the active turn, the abort is late
// and must be ignored.
func (s *Session) handleAbort() {
	cur := s.currentTurnID.Load()
	if s.lastPlayingTurnID != 0 && s.lastPlayingTurnID != cur {
		s.logger.Debug("late abort ignored", "session_id", s.opts.SessionID, "last_playing", s.lastPlayingTurnID, "current", cur)
		return
	}
	if cur == 0 {
		s.logger.Debug("abort in idle ignored", "session_id", s.opts.SessionID)
		return
	}
	s.logger.Info("abort current turn", "session_id", s.opts.SessionID, "turn", cur)
	s.abortCurrent()
}

func (s *Session) abortCurrent() {
	if s.turnCancel != nil {
		s.turnCancel()
		s.turnCancel = nil
	}
	s.currentTurnID.Store(0)
	for {
		select {
		case f := <-s.outQueue:
			f.done()
		default:
			goto drained
		}
	}
drained:
	_ = s.sendJSON(protocol.TTSMessage{Type: "tts", State: "stop", SessionID: s.opts.SessionID})
	s.setState("listening")
}

// audioSender paces outbound wire frames at 60 ms per frame (2-frame initial burst).
func (s *Session) audioSender() {
	const frameDur = protocol.FrameDurationMS * time.Millisecond
	var nextSend time.Time
	var lastSend time.Time
	burstLeft := 0
	for {
		select {
		case <-s.connCtx.Done():
			return
		case f := <-s.outQueue:
			if f.turnID != s.currentTurnID.Load() {
				f.done()
				continue
			}
			now := time.Now()
			if lastSend.IsZero() || now.Sub(lastSend) > 2*frameDur {
				// fresh burst: this frame goes immediately, next one immediately too
				burstLeft = 1
				nextSend = now.Add(frameDur)
			} else if burstLeft > 0 {
				burstLeft--
			} else if wait := time.Until(nextSend); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-s.connCtx.Done():
					timer.Stop()
					f.done()
					return
				}
				if f.turnID != s.currentTurnID.Load() {
					f.done()
					continue
				}
				nextSend = nextSend.Add(frameDur)
				if nextSend.Before(time.Now()) {
					nextSend = time.Now().Add(frameDur)
				}
			}
			if f.turnID != s.currentTurnID.Load() {
				f.done()
				continue
			}
			ctx, cancel := context.WithTimeout(s.connCtx, 5*time.Second)
			err := s.opts.Output.SendWire(ctx, f.data)
			cancel()
			if err != nil {
				s.logger.Debug("send audio failed", "session_id", s.opts.SessionID, "err", err)
			}
			lastSend = time.Now()
			f.done()
		}
	}
}

// History returns a copy of the in-event-loop dialogue history (for tests/status).
func (s *Session) CurrentTurnID() uint64 { return s.currentTurnID.Load() }
