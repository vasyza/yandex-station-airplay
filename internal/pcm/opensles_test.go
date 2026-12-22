//go:build (linux && (arm || arm64 || amd64)) || darwin

package pcm

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func queueFixture(t *testing.T) (*openSLDevice, *uint32, *[][]byte) {
	t.Helper()
	memory, err := unix.Mmap(-1, 0, slBuffers*slBufferSize, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Munmap(memory) })
	count, received := new(uint32), new([][]byte)
	d := &openSLDevice{memory: memory, state: func(state *slQueueState) uint32 { state.Count = *count; return 0 },
		enqueue: func(data []byte) uint32 {
			// OpenSL retains this address until the queue consumes the buffer.
			*received = append(*received, data)
			*count++
			return 0
		}, play: func(uint32) uint32 { return 0 }, clear: func() uint32 { *count = 0; return 0 }}
	return d, count, received
}

// Reusing a queued buffer or returning a byte count instead of frames corrupts audio.
func TestOpenSLQueueRetainsPCMAndWaitsForFreeSlots(t *testing.T) {
	d, count, received := queueFixture(t)
	for i := range slBuffers {
		value := byte(i + 1)
		input := bytes.Repeat([]byte{value}, slBufferSize)
		if written := d.write(input); written != slBufferSize/4 {
			t.Fatalf("frame count=%d", written)
		}
		clear(input)
	}
	if written := d.write(bytes.Repeat([]byte{99}, slBufferSize)); written != -int(syscall.EAGAIN) || len(*received) != slBuffers {
		t.Fatalf("full queue was overwritten: written=%d", written)
	}
	for i := range slBuffers {
		value := byte(i + 1)
		queued := (*received)[i]
		if len(queued) != slBufferSize || &queued[0] != &d.memory[i*slBufferSize] ||
			!bytes.Equal(queued, bytes.Repeat([]byte{value}, slBufferSize)) {
			t.Fatal("native queue did not retain its PCM buffer")
		}
	}
	*count = slBuffers - 1
	if written := d.write([]byte{4, 3, 2, 1}); written != 1 || !bytes.Equal((*received)[slBuffers], []byte{4, 3, 2, 1}) {
		t.Fatalf("released slot not reused with exact tail: written=%d", written)
	}
}

func TestOpenSLDrainStartsShortStreamOnceAndWaits(t *testing.T) {
	d, count, _ := queueFixture(t)
	var states []uint32
	d.play = func(state uint32) uint32 { states = append(states, state); return 0 }
	if d.write([]byte{1, 2, 3, 4}) != 1 || len(states) != 0 {
		t.Fatal("stream started before prebuffering")
	}
	for range 2 {
		if d.drain() != -int(syscall.EAGAIN) {
			t.Fatal("queued audio reported as drained")
		}
	}
	*count = 0
	if d.drain() != 0 || !slices.Equal(states, []uint32{3}) {
		t.Fatalf("short stream started repeatedly or lost tail: %v", states)
	}
}

func TestOpenSLDropStopsBeforeClearing(t *testing.T) {
	d, _, _ := queueFixture(t)
	var calls []string
	d.play = func(state uint32) uint32 {
		if state != 1 {
			t.Fatal("drop did not select STOPPED")
		}
		calls = append(calls, "stop")
		return 0
	}
	d.clear = func() uint32 { calls = append(calls, "clear"); return 0 }
	d.drop()
	if !slices.Equal(calls, []string{"stop", "clear"}) {
		t.Fatalf("drop order=%v", calls)
	}
}

func TestOpenSLReportsNativeFailureAndCancellation(t *testing.T) {
	d, count, _ := queueFixture(t)
	*count = slBuffers + 1
	if code := d.write([]byte{1, 2, 3, 4}); code != -int(syscall.EIO) || d.err(code) == nil {
		t.Fatal("impossible native queue count accepted")
	}
	d, count, _ = queueFixture(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	d.state = func(state *slQueueState) uint32 { state.Count = slBuffers; cancel(); return 0 }
	if err := transfer(ctx, bytes.NewReader([]byte{1, 2, 3, 4}), d); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation=%v", err)
	}
}

func TestOpenSLPropagatesNativeErrors(t *testing.T) {
	for _, step := range []string{"state", "enqueue", "play"} {
		t.Run(step, func(t *testing.T) {
			d, _, _ := queueFixture(t)
			switch step {
			case "state":
				d.state = func(*slQueueState) uint32 { return 13 }
			case "enqueue":
				d.enqueue = func([]byte) uint32 { return 13 }
			case "play":
				d.play = func(uint32) uint32 { return 13 }
				if d.write([]byte{1, 2, 3, 4}) != 1 {
					t.Fatal("first buffer failed before the player started")
				}
			}
			code := d.write([]byte{1, 2, 3, 4})
			if code != -int(syscall.EIO) || !strings.Contains(d.err(code).Error(), "result 13") {
				t.Fatalf("native %s error lost: code=%d error=%v", step, code, d.err(code))
			}
		})
	}
}

func TestOpenSLValidatesBeforeLoadingLibrary(t *testing.T) {
	t.Setenv("STATION_PCM_LIBRARY", "/missing-open-sl-library")
	for _, cfg := range []Config{{Rate: 22050}, {Rate: 44100, Device: "hw:0"}} {
		if err := playOpenSL(t.Context(), strings.NewReader(""), cfg); err == nil || strings.Contains(err.Error(), "load OpenSL") {
			t.Fatalf("invalid native settings attempted to load a library: %v", err)
		}
	}
	if err := checkOpenSL(); err == nil || !strings.Contains(err.Error(), "missing-open-sl-library") {
		t.Fatalf("OpenSL library override ignored: %v", err)
	}
}

func TestNativeBackendMarkerMatchesSelectedLoader(t *testing.T) {
	// Android hosts can also have an isolated glibc userspace. Its helper must
	// select ALSA despite Android system library paths existing on that host.
	t.Setenv("STATION_PCM_BACKEND", "alsa")
	if androidPCM() {
		t.Fatal("glibc loader marker selected the Android backend")
	}
	t.Setenv("STATION_PCM_BACKEND", "opensl")
	if !androidPCM() {
		t.Fatal("Bionic loader marker selected the ALSA backend")
	}
}
