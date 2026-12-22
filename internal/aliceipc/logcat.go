package aliceipc

import (
	"bufio"
	"context"
	"errors"
	"log"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	androidLogcatBin = "/system/bin/logcat"
	androidMediaBin  = "/system/bin/media"
)

type LogcatConfig struct {
	Binary      string
	MediaBinary string
	Logger      *log.Logger
}

type playbackOwner int

const (
	ownerAirPlay playbackOwner = iota
	ownerNative
)

type commandSource int

const (
	sourceNone commandSource = iota
	sourceVoice
	sourceDirective
)

type nativeStartKind int

const (
	nativeStartNone nativeStartKind = iota
	nativeStartDirective
	nativeStartPlaying
)

type logcatDecision struct {
	requested     string
	airplayAction string
	pauseNative   bool
}

type logcatTracker struct {
	mu                   sync.Mutex
	owner                playbackOwner
	nativePlaying        bool
	lastAction           string
	lastAt               time.Time
	suppressNativeEnd    time.Time
	ignorePauseEnd       time.Time
	yieldToNativeAt      time.Time
	lastDirectivePauseAt time.Time
	lastPlayingPauseAt   time.Time
}

func (t *logcatTracker) onAirPlayPlaying(now time.Time) logcatDecision {
	t.mu.Lock()
	defer t.mu.Unlock()
	// Ignore brief playback tail right after we paused AirPlay for native audio.
	if now.Sub(t.yieldToNativeAt) < 1500*time.Millisecond {
		return logcatDecision{}
	}
	t.owner = ownerAirPlay
	if now.Sub(t.lastPlayingPauseAt) < 500*time.Millisecond {
		return logcatDecision{}
	}
	t.nativePlaying = false
	t.lastPlayingPauseAt = now
	t.ignorePauseEnd = now.Add(2 * time.Second)
	return logcatDecision{requested: "airplay_active", pauseNative: true}
}

func (t *logcatTracker) accept(line string, connected bool, now time.Time) logcatDecision {
	t.mu.Lock()
	defer t.mu.Unlock()

	if isNativeAudioStop(line) {
		t.nativePlaying = false
	}

	// Native Yandex audio player starting (e.g. "Алиса, включи..." or Alice also
	// resuming her own music when the user said "Алиса, продолжай").
	if startKind := parseNativeAudioStart(line); startKind != nativeStartNone {
		if connected && now.Before(t.suppressNativeEnd) {
			// AirPlay owns the recent resume/next/previous voice command: stop Alice's
			// native player so both sources never overlap. Debounce directive-level and
			// GST_STATE_PLAYING triggers independently so slow buffering is still caught.
			last := &t.lastDirectivePauseAt
			if startKind == nativeStartPlaying {
				last = &t.lastPlayingPauseAt
			}
			if now.Sub(*last) < 500*time.Millisecond {
				return logcatDecision{}
			}
			*last = now
			t.ignorePauseEnd = now.Add(2 * time.Second)
			return logcatDecision{requested: "suppress_native", pauseNative: true}
		}
		// User explicitly asked Alice to play native audio: yield ownership to Alice
		// and pause AirPlay if a sender is connected.
		t.nativePlaying = true
		t.owner = ownerNative
		if !connected {
			return logcatDecision{}
		}
		t.yieldToNativeAt = now
		if t.lastAction == "pause" && now.Sub(t.lastAt) < 2*time.Second {
			return logcatDecision{}
		}
		t.lastAction = "pause"
		t.lastAt = now
		return logcatDecision{requested: "native_audio_play", airplayAction: "pause"}
	}

	requested, action, source, recognized := parseLogcatAction(line)
	if action == "" {
		// A new non-media Alice voice request (e.g. "включи джаз") cancels any
		// active suppression window immediately.
		if recognized {
			t.suppressNativeEnd = time.Time{}
		}
		return logcatDecision{}
	}
	// Never let directives emitted by our own native pause bounce back to AirPlay,
	// while still honoring an immediate human voice "стоп".
	if source == sourceDirective && action == "pause" && now.Before(t.ignorePauseEnd) {
		return logcatDecision{}
	}
	if !connected {
		return logcatDecision{}
	}
	// While Alice owns playback (either actively playing or most recently played),
	// keep resume/next/previous on Alice instead of waking paused AirPlay.
	if t.owner == ownerNative && action != "pause" {
		return logcatDecision{}
	}
	if action == "pause" && source == sourceVoice {
		t.suppressNativeEnd = time.Time{}
	}
	if action == t.lastAction && now.Sub(t.lastAt) < 2*time.Second {
		return logcatDecision{}
	}
	t.lastAction = action
	t.lastAt = now
	if action == "resume" || action == "next" || action == "previous" {
		// Suppress Alice's native music player for a few seconds in case Megamind
		// also starts Yandex Music in response to "продолжай" / "дальше" / "назад".
		t.suppressNativeEnd = now.Add(8 * time.Second)
	}
	return logcatDecision{requested: requested, airplayAction: action}
}

func parseRoutedDirective(line string) (string, bool) {
	idx := strings.Index(line, "routeDirective (")
	if idx < 0 {
		return "", false
	}
	rest := line[idx+len("routeDirective ("):]
	closeParen := strings.IndexByte(rest, ')')
	if closeParen < 0 {
		return "", false
	}
	name := rest[closeParen+1:]
	if cut := strings.IndexAny(name, ". "); cut >= 0 {
		name = name[:cut]
	}
	if name == "" {
		return "", false
	}
	return name, true
}

func isNativeAudioStop(line string) bool {
	if name, ok := parseRoutedDirective(line); ok && name == "audio_stop" {
		return true
	}
	if strings.Contains(line, "Erase audio player session") ||
		strings.Contains(line, "Music session changed to player_finish:") {
		return true
	}
	// Only match GStreamer [audio ...] streams, never Alice TTS [voice ...] streams.
	if strings.Contains(line, "[audio ") {
		return strings.Contains(line, "to GST_STATE_PAUSED") ||
			strings.Contains(line, "to GST_STATE_NULL") ||
			strings.Contains(line, "switchUserState from PLAYING to ")
	}
	return false
}

func parseNativeAudioStart(line string) nativeStartKind {
	if name, ok := parseRoutedDirective(line); ok {
		switch name {
		case "audio_play", "music_play", "radio_play":
			return nativeStartDirective
		}
	}
	// Only match GStreamer [audio ...] streams, never Alice TTS [voice ...] streams.
	if strings.Contains(line, "[audio ") {
		if strings.Contains(line, "to GST_STATE_PLAYING") ||
			(strings.Contains(line, "switchUserState ") && strings.HasSuffix(strings.TrimSpace(line), "to PLAYING")) {
			return nativeStartPlaying
		}
	}
	return nativeStartNone
}

// parseLogcatAction extracts a media control action from Android quark-native
// logcat lines (quick-command spotter, recognized Alice phrase, or routed
// playback/player directives). Never logs user utterances.
func parseLogcatAction(line string) (requested, action string, source commandSource, recognized bool) {
	if idx := strings.Index(line, "Command phrase spotted:"); idx >= 0 {
		phrase := strings.TrimSpace(line[idx+len("Command phrase spotted:"):])
		req, act := androidCommand(phrase)
		return req, act, sourceVoice, false
	}
	if idx := strings.Index(line, "onAliceStateChanged: BUSY, recognizedPhrase='"); idx >= 0 {
		rest := line[idx+len("onAliceStateChanged: BUSY, recognizedPhrase='"):]
		if end := strings.IndexByte(rest, '\''); end > 0 {
			req, act := androidCommand(rest[:end])
			return req, act, sourceVoice, true
		}
	}
	if name, ok := parseRoutedDirective(line); ok {
		switch name {
		case "player_pause", "playback_pause":
			return "stop", "pause", sourceDirective, false
		case "player_continue":
			return "resume", "resume", sourceDirective, false
		case "player_next_track":
			return "next", "next", sourceDirective, false
		case "player_previous_track", "player_replay":
			return "previous", "previous", sourceDirective, false
		}
	}
	return "", "", sourceNone, false
}

func androidCommand(text string) (requested, action string) {
	if req, act := command(text); act != "" {
		return req, act
	}
	text = strings.ToLower(strings.TrimSpace(text))
	text = strings.ReplaceAll(text, "ё", "е")
	text = strings.Join(strings.Fields(text), " ")
	text = strings.TrimPrefix(text, "алиса ")
	text = strings.TrimPrefix(text, "пожалуйста ")
	text = strings.TrimSuffix(text, " пожалуйста")
	switch text {
	case "играй", "продолжать":
		return "resume", "resume"
	case "дальше", "следующий", "следующая", "следующий трек", "следующая песня", "вперед", "переключи", "переключи трек", "переключи песню":
		return "next", "next"
	case "назад", "предыдущий", "предыдущая", "предыдущий трек", "предыдущая песня", "прошлый трек", "прошлая песня":
		return "previous", "previous"
	default:
		return "", ""
	}
}

func pauseAndroidNativeMedia(ctx context.Context, mediaBin string) error {
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return exec.CommandContext(callCtx, mediaBin, "dispatch", "pause").Run()
}

// RunLogcat watches Android quark-native logcat for Alice voice media commands
// (both wake-word requests and quick-command spotter phrases like "стоп") and
// dispatches AirPlay 2 MediaRemote control actions while a sender is connected,
// arbitrating playback priority against Alice's native music player.
func RunLogcat(ctx context.Context, cfg LogcatConfig, playback func() (connected, playing bool), control func(context.Context, string) error) error {
	if playback == nil || control == nil {
		return errors.New("Alice logcat listener requires sender callbacks")
	}
	logger := cfg.Logger
	if logger == nil {
		logger = log.Default()
	}
	bin := cfg.Binary
	if bin == "" {
		bin = androidLogcatBin
	}
	mediaBin := cfg.MediaBinary
	if mediaBin == "" {
		mediaBin = androidMediaBin
	}
	if _, err := os.Stat(bin); err != nil {
		logger.Printf("alice_logcat_disabled reason=missing_binary")
		return nil
	}
	jobs := make(chan job, 2)
	nativePauses := make(chan struct{}, 1)
	var state logcatTracker
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case j := <-jobs:
				connected, _ := playback()
				if ctx.Err() != nil || !connected || time.Since(j.at) > 2*time.Second {
					logger.Print("alice_logcat_media_skipped reason=stale_or_disconnected")
					continue
				}
				callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				err := control(callCtx, j.action)
				cancel()
				if err != nil {
					logger.Printf("alice_logcat_media_failed action=%s error=%v", j.action, err)
				} else {
					logger.Printf("alice_logcat_media_sent action=%s", j.action)
				}
			}
		}
	})
	wg.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-nativePauses:
				if err := pauseAndroidNativeMedia(ctx, mediaBin); err != nil {
					if ctx.Err() == nil {
						logger.Printf("alice_logcat_native_pause_failed error=%v", err)
					}
				} else {
					logger.Print("alice_logcat_native_paused")
				}
			}
		}
	})
	wg.Go(func() {
		watchAirPlayPlayback(ctx, playback, &state, logger, nativePauses)
	})
	defer wg.Wait()

	for ctx.Err() == nil {
		err := streamLogcat(ctx, bin, &state, logger, playback, jobs, nativePauses)
		if ctx.Err() != nil {
			break
		}
		logger.Printf("alice_logcat_restart error_type=%T", err)
		select {
		case <-ctx.Done():
		case <-time.After(2 * time.Second):
		}
	}
	return nil
}

// watchAirPlayPlayback promotes AirPlay back to active playback owner when the
// sender starts sustained audible audio, pausing Alice's native music if active.
func watchAirPlayPlayback(ctx context.Context, playback func() (connected, audible bool), state *logcatTracker, logger *log.Logger, nativePauses chan<- struct{}) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	var audibleSince time.Time
	var claimed bool
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			_, audible := playback()
			if !audible {
				audibleSince = time.Time{}
				claimed = false
				continue
			}
			if audibleSince.IsZero() {
				audibleSince = now
				continue
			}
			// Require sustained audible audio (>=450ms) so short system chimes
			// or SETUP/FLUSH probes do not interrupt Alice's music.
			if !claimed && now.Sub(audibleSince) >= 450*time.Millisecond {
				claimed = true
				if d := state.onAirPlayPlaying(now); d.pauseNative {
					select {
					case nativePauses <- struct{}{}:
						logger.Print("alice_logcat_suppress_native reason=airplay_active")
					default:
					}
				}
			}
		}
	}
}

func streamLogcat(ctx context.Context, bin string, state *logcatTracker, logger *log.Logger, playback func() (connected, playing bool), jobs chan<- job, nativePauses chan<- struct{}) error {
	cmd := exec.CommandContext(ctx, bin, "-T", "1", "-v", "raw", "-s", "quark-native:I")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = time.Second
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	logger.Print("alice_logcat_connected")
	startedAt := time.Now()
	scanner := bufio.NewScanner(stdout)
	scanner.Buffer(make([]byte, 0, 16*1024), 256*1024)
	for scanner.Scan() {
		line := scanner.Text()
		// Skip the single historical tail line emitted immediately by logcat -T 1.
		if time.Since(startedAt) < 300*time.Millisecond {
			continue
		}
		if ctx.Err() != nil {
			continue
		}
		connected, _ := playback()
		decision := state.accept(line, connected, time.Now())
		if decision.pauseNative {
			select {
			case nativePauses <- struct{}{}:
				logger.Print("alice_logcat_suppress_native")
			default:
			}
		}
		if decision.airplayAction != "" {
			select {
			case jobs <- job{action: decision.airplayAction, at: time.Now()}:
				logger.Printf("alice_logcat_command requested=%s action=%s", decision.requested, decision.airplayAction)
			default:
				logger.Print("alice_logcat_control_skipped reason=busy")
			}
		}
	}
	scanErr := scanner.Err()
	waitErr := cmd.Wait()
	if scanErr != nil {
		return scanErr
	}
	return waitErr
}
