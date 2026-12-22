package audio

import (
	"encoding/binary"
	"testing"
	"time"
)

func TestPCMAudible(t *testing.T) {
	silent := make([]byte, 352*4)
	if pcmAudible(silent) {
		t.Fatal("all-zero PCM reported audible")
	}
	// Low-level 16-bit dither (+/-2 LSB) should still count as silence.
	dither := make([]byte, 352*4)
	pos2, neg2 := int16(2), int16(-2)
	binary.LittleEndian.PutUint16(dither[0:], uint16(pos2))
	binary.LittleEndian.PutUint16(dither[2:], uint16(neg2))
	if pcmAudible(dither) {
		t.Fatal("low-level dither PCM reported audible")
	}
	music := make([]byte, 352*4)
	sig := int16(-128)
	binary.LittleEndian.PutUint16(music[100:], uint16(sig))
	if !pcmAudible(music) {
		t.Fatal("real PCM signal reported silent")
	}
}

func TestPlayerAudibleWindow(t *testing.T) {
	var p Player
	if p.Audible(250 * time.Millisecond) {
		t.Fatal("new player reported audible")
	}
	now := time.Now()
	p.markAudible(now)
	if !p.Audible(250 * time.Millisecond) {
		t.Fatal("recently audible player reported silent")
	}
	p.markAudible(now.Add(-500 * time.Millisecond))
	if p.Audible(250 * time.Millisecond) {
		t.Fatal("stale audible player stayed audible")
	}
	p.markAudible(now)
	p.clearAudible()
	if p.Audible(250 * time.Millisecond) {
		t.Fatal("cleared player reported audible")
	}
}
