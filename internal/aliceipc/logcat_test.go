package aliceipc

import (
	"testing"
	"time"
)

func TestParseLogcatAction(t *testing.T) {
	cases := []struct {
		line string
		want string
	}{
		{
			"[4377:4895] [2026-12-23 01:53:40.469] [sdk] [info] [alice_state_machine.cpp:426] onAliceStateChanged: BUSY, recognizedPhrase='Стоп'",
			"pause",
		},
		{
			"[4377:4895] [2026-12-23 01:53:40.714] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx9b17a9c1)player_pause.activation via LegacyPlayerDirectiveHandler, vins=25dac1f9",
			"pause",
		},
		{
			"[4377:4895] [2026-12-23 01:59:10.590] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx49c0bf7f)playback_pause.command via PlaybackControlCapability, vins=bfb07185",
			"pause",
		},
		{
			"[4377:4895] [2026-12-23 01:53:44.761] [sdk] [info] [command_spotter_capability.cpp:312] Command phrase spotted: стоп",
			"pause",
		},
		{
			"[4377:4895] [2026-12-23 01:53:45.192] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx611f7d2c)player_pause.command via LegacyPlayerDirectiveHandler, vins=092c02e4",
			"pause",
		},
		{
			"[4377:4895] [2026-12-23 01:53:50.600] [sdk] [info] [command_spotter_capability.cpp:312] Command phrase spotted: продолжи",
			"resume",
		},
		{
			"[4377:4895] [2026-12-23 01:53:50.600] [sdk] [info] [command_spotter_capability.cpp:312] Command phrase spotted: играй",
			"resume",
		},
		{
			"[4377:4895] [2026-12-23 01:53:50.600] [sdk] [info] [alice_state_machine.cpp:426] onAliceStateChanged: BUSY, recognizedPhrase='Продолжать'",
			"resume",
		},
		{
			"[4377:4895] [2026-12-23 01:53:50.600] [sdk] [info] [command_spotter_capability.cpp:312] Command phrase spotted: дальше",
			"next",
		},
		{
			"[4377:4895] [2026-12-23 01:53:50.600] [sdk] [info] [command_spotter_capability.cpp:312] Command phrase spotted: назад",
			"previous",
		},
		{
			"[4377:4895] [2026-12-23 01:53:51.000] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx12345678)player_continue.activation via LegacyPlayerDirectiveHandler",
			"resume",
		},
		{
			"[4377:4895] [2026-12-23 01:53:51.000] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx12345678)player_next_track.command via LegacyPlayerDirectiveHandler",
			"next",
		},
		{
			"[4377:4895] [2026-12-23 01:53:51.000] [sdk] [info] [directive_sequencer.cpp:767] routeDirective (xx12345678)player_previous_track.command via LegacyPlayerDirectiveHandler",
			"previous",
		},
		{
			"[4377:4895] [2026-12-23 01:53:40.469] [sdk] [info] [alice_state_machine.cpp:426] onAliceStateChanged: BUSY, recognizedPhrase='Который час'",
			"",
		},
		{
			"[4377:5256] [2026-12-23 01:54:01.436] [spotters] Changing status of spotter 'стоп' to '1'",
			"",
		},
	}
	for _, tc := range cases {
		_, got, _, _ := parseLogcatAction(tc.line)
		if got != tc.want {
			t.Errorf("parseLogcatAction(%q) = %q, want %q", tc.line, got, tc.want)
		}
	}
}

func TestLogcatTrackerDeduplicatesSingleUtterance(t *testing.T) {
	var tr logcatTracker
	base := time.Now()
	d1 := tr.accept("Command phrase spotted: стоп", true, base)
	d2 := tr.accept("onAliceStateChanged: BUSY, recognizedPhrase='стоп'", true, base.Add(60*time.Millisecond))
	d3 := tr.accept("routeDirective (xx611f7d2c)player_pause.command via LegacyPlayerDirectiveHandler", true, base.Add(400*time.Millisecond))
	if d1.airplayAction != "pause" || d2.airplayAction != "" || d3.airplayAction != "" {
		t.Fatalf("dedupe failed: got (%q, %q, %q), want (pause, '', '')", d1.airplayAction, d2.airplayAction, d3.airplayAction)
	}
	// A different action immediately after must not be suppressed.
	d4 := tr.accept("Command phrase spotted: продолжи", true, base.Add(500*time.Millisecond))
	if d4.airplayAction != "resume" {
		t.Fatalf("different action suppressed: got %q, want resume", d4.airplayAction)
	}
	// The same action after the 2s window fires again.
	d5 := tr.accept("Command phrase spotted: продолжи", true, base.Add(3*time.Second))
	if d5.airplayAction != "resume" {
		t.Fatalf("action after dedupe window suppressed: got %q, want resume", d5.airplayAction)
	}
}

func TestLogcatTrackerIgnoresAliceTTSVoiceStream(t *testing.T) {
	var tr logcatTracker
	base := time.Now()
	// Asking Alice the time plays TTS via GStreamer [voice ...]; AirPlay must stay untouched.
	d1 := tr.accept("onAliceStateChanged: BUSY, recognizedPhrase='Который час'", true, base)
	d2 := tr.accept("[gstreamer_audio_player2.cpp:1220] [voice mark=yxLo0X live] State changed from GST_STATE_PAUSED to GST_STATE_PLAYING", true, base.Add(300*time.Millisecond))
	d3 := tr.accept("[gstreamer_audio_player2.cpp:1220] [voice mark=yxLo0X live] State changed from GST_STATE_PLAYING to GST_STATE_PAUSED", true, base.Add(2*time.Second))
	if d1 != (logcatDecision{}) || d2 != (logcatDecision{}) || d3 != (logcatDecision{}) {
		t.Fatalf("TTS voice stream triggered playback arbitration: %+v %+v %+v", d1, d2, d3)
	}
}

func TestLogcatTrackerArbitratesAirPlayVsNativeAudio(t *testing.T) {
	var tr logcatTracker
	base := time.Now()

	// 1. User says "продолжай" while AirPlay owns playback: AirPlay resumes and
	// Alice's concurrent audio_play + GStreamer [audio ...] start are suppressed.
	d1 := tr.accept("onAliceStateChanged: BUSY, recognizedPhrase='продолжай'", true, base)
	if d1.airplayAction != "resume" || d1.pauseNative {
		t.Fatalf("resume decision=%+v", d1)
	}
	// Alice speaks TTS ("Включаю") before starting audio_play: must be ignored.
	if d := tr.accept("[gstreamer_audio_player2.cpp:1220] [voice mark=yxLo0X live] State changed from GST_STATE_PAUSED to GST_STATE_PLAYING", true, base.Add(1800*time.Millisecond)); d != (logcatDecision{}) {
		t.Fatalf("TTS voice triggered decision: %+v", d)
	}
	// 2.8s later, Megamind routes audio_play and GStreamer hits PLAYING 56ms after.
	d2 := tr.accept("routeDirective (xx65e004ae)audio_play.activation via AudioPlayerCapability", true, base.Add(2800*time.Millisecond))
	if !d2.pauseNative || d2.airplayAction != "" {
		t.Fatalf("expected native suppression on audio_play, got %+v", d2)
	}
	d3 := tr.accept("[audio stream=121984254 mark=wLVVEM] switchUserState from UNSET to PLAYING", true, base.Add(2820*time.Millisecond))
	if !d3.pauseNative || d3.airplayAction != "" {
		t.Fatalf("expected independent native suppression on [audio ...] PLAYING, got %+v", d3)
	}
	// Adjacent GST_STATE_PLAYING 37ms later collapses into the same playing pause.
	if d := tr.accept("[audio stream=121984254 mark=wLVVEM] State changed from GST_STATE_PAUSED to GST_STATE_PLAYING", true, base.Add(2857*time.Millisecond)); d != (logcatDecision{}) {
		t.Fatalf("expected adjacent PLAYING line to debounce, got %+v", d)
	}
	// Any directive pause emitted by our own native suppression must not pause AirPlay.
	d4 := tr.accept("routeDirective (xx49c0bf7f)playback_pause.command via PlaybackControlCapability", true, base.Add(3200*time.Millisecond))
	if d4.airplayAction != "" {
		t.Fatalf("self-triggered directive pause leaked to AirPlay: %+v", d4)
	}

	// 2. User immediately asks Alice for Yandex Music ("включи джаз") even inside the
	// old 8s window: non-media recognizedPhrase clears suppression, so audio_play yields
	// ownership to Alice and pauses AirPlay.
	tr.accept("onAliceStateChanged: BUSY, recognizedPhrase='Включи джаз'", true, base.Add(5*time.Second))
	d5 := tr.accept("routeDirective (xx11223344)audio_play.activation via AudioPlayerCapability", true, base.Add(6*time.Second))
	if d5.airplayAction != "pause" || d5.pauseNative {
		t.Fatalf("expected AirPlay pause on explicit Alice music request, got %+v", d5)
	}
	// While Alice owns playback, "дальше" stays with Alice.
	if d := tr.accept("Command phrase spotted: дальше", true, base.Add(10*time.Second)); d != (logcatDecision{}) {
		t.Fatalf("next command leaked to paused AirPlay while Alice owned playback: %+v", d)
	}
	// User pauses Alice ("стоп"), then says "продолжи": Alice remains last owner,
	// so AirPlay must NOT wake up.
	tr.accept("[audio stream=999 mark=abc] State changed from GST_STATE_PLAYING to GST_STATE_PAUSED", true, base.Add(12*time.Second))
	if d := tr.accept("Command phrase spotted: продолжи", true, base.Add(15*time.Second)); d != (logcatDecision{}) {
		t.Fatalf("resume leaked to AirPlay when Alice was last owner: %+v", d)
	}

	// 3. Alice starts playing again, then the user hits Play on their MacBook:
	// AirPlay reclaims ownership and pauses Alice's native playback.
	tr.accept("[audio stream=999 mark=abc] State changed from GST_STATE_PAUSED to GST_STATE_PLAYING", true, base.Add(16*time.Second))
	d6 := tr.onAirPlayPlaying(base.Add(20 * time.Second))
	if !d6.pauseNative || d6.airplayAction != "" {
		t.Fatalf("expected AirPlay playback to pause active native music, got %+v", d6)
	}
	// Subsequent "продолжи" controls AirPlay again.
	d7 := tr.accept("Command phrase spotted: продолжи", true, base.Add(25*time.Second))
	if d7.airplayAction != "resume" {
		t.Fatalf("AirPlay resume not restored after reclaiming ownership: %+v", d7)
	}

	// 4. Even on a fresh tracker (e.g. Alice was already playing before startup),
	// starting audible AirPlay playback pauses Alice's native player.
	var fresh logcatTracker
	if d := fresh.onAirPlayPlaying(base); !d.pauseNative || d.airplayAction != "" {
		t.Fatalf("expected fresh tracker AirPlay start to pause native audio, got %+v", d)
	}
}
