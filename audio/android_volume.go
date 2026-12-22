package audio

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const androidServiceBin = "/system/bin/service"

func hasAndroidAudioService() bool {
	_, svc := os.Stat(androidServiceBin)
	_, sl := os.Stat("/system/lib64/libOpenSLES.so")
	return svc == nil && sl == nil
}

func dbToAndroidVolume(db float64) int {
	if db <= -30 {
		return 0
	}
	if db >= 0 {
		return 100
	}
	return int(math.Round((db + 30.0) / 30.0 * 100.0))
}

func androidVolumeToDB(idx int) float64 {
	if idx <= 0 {
		return -144
	}
	if idx >= 100 {
		return 0
	}
	return float64(idx)/100.0*30.0 - 30.0
}

func parseAndroidVolumeParcel(output string) (int, error) {
	start := strings.Index(output, "Parcel(")
	if start < 0 {
		return 0, fmt.Errorf("unexpected service output: %q", strings.TrimSpace(output))
	}
	rest := output[start+len("Parcel("):]
	if end := strings.IndexByte(rest, ')'); end >= 0 {
		rest = rest[:end]
	}
	fields := strings.Fields(rest)
	if len(fields) < 2 || fields[0] != "00000000" {
		return 0, fmt.Errorf("binder error in service output: %q", strings.TrimSpace(output))
	}
	val, err := strconv.ParseUint(fields[1], 16, 32)
	if err != nil || val > 100 {
		return 0, fmt.Errorf("invalid volume index %q", fields[1])
	}
	return int(val), nil
}

func readAndroidVolume(ctx context.Context) (int, error) {
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	out, err := exec.CommandContext(callCtx, androidServiceBin, "call", "audio", "15", "i32", "3").Output()
	if err != nil {
		return 0, err
	}
	return parseAndroidVolumeParcel(string(out))
}

func writeAndroidVolume(ctx context.Context, idx int) error {
	if idx < 0 {
		idx = 0
	}
	if idx > 100 {
		idx = 100
	}
	callCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return exec.CommandContext(callCtx, androidServiceBin, "call", "audio", "7", "i32", "3", "i32", strconv.Itoa(idx), "i32", "1", "s16", "android").Run()
}

// androidVolumeController synchronizes AirPlay volume bidirectionally with
// Android AudioService STREAM_MUSIC (0..100) via a coalescing worker.
type androidVolumeController struct {
	mu        sync.Mutex
	desired   int
	pending   bool
	lastHW    int
	haveHW    bool
	lastWrite time.Time
	wake      chan struct{}
}

func newAndroidVolumeController(p *Player) *androidVolumeController {
	if !hasAndroidAudioService() {
		return nil
	}
	hw := &androidVolumeController{
		lastHW: -1,
		wake:   make(chan struct{}, 1),
	}
	go hw.run(p)
	return hw
}

func (hw *androidVolumeController) syncFromHardware(p *Player) bool {
	if hw == nil {
		return false
	}
	idx, err := readAndroidVolume(p.Context)
	if err != nil {
		return false
	}
	hw.mu.Lock()
	if hw.pending {
		hw.mu.Unlock()
		return true
	}
	hw.lastHW = idx
	hw.haveHW = true
	hw.mu.Unlock()
	p.storeHardwareVolume(androidVolumeToDB(idx), idx > 0)
	return true
}

func (hw *androidVolumeController) scheduleSet(idx int) {
	if hw == nil {
		return
	}
	hw.mu.Lock()
	if !hw.pending && hw.haveHW && hw.lastHW == idx {
		hw.mu.Unlock()
		return
	}
	hw.desired = idx
	hw.pending = true
	hw.mu.Unlock()
	select {
	case hw.wake <- struct{}{}:
	default:
	}
}

func (hw *androidVolumeController) run(p *Player) {
	ticker := time.NewTicker(600 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-p.Context.Done():
			return
		case <-hw.wake:
			for {
				hw.mu.Lock()
				if !hw.pending {
					hw.mu.Unlock()
					break
				}
				target := hw.desired
				hw.pending = false
				hw.mu.Unlock()
				if err := writeAndroidVolume(p.Context, target); err != nil {
					if p.Context.Err() == nil {
						p.Logf("android hardware volume set(%d): %v", target, err)
					}
					continue
				}
				hw.mu.Lock()
				hw.lastHW = target
				hw.haveHW = true
				hw.lastWrite = time.Now()
				hw.mu.Unlock()
			}
		case <-ticker.C:
			owner := p.Current()
			if owner == nil {
				continue
			}
			hw.mu.Lock()
			busy := hw.pending || time.Since(hw.lastWrite) < 900*time.Millisecond
			prevHW, haveHW := hw.lastHW, hw.haveHW
			hw.mu.Unlock()
			if busy {
				continue
			}
			idx, err := readAndroidVolume(p.Context)
			if err != nil {
				continue
			}
			if haveHW && idx == prevHW {
				continue
			}
			hw.mu.Lock()
			if hw.pending || time.Since(hw.lastWrite) < 900*time.Millisecond {
				hw.mu.Unlock()
				continue
			}
			hw.lastHW = idx
			hw.haveHW = true
			hw.mu.Unlock()
			db := androidVolumeToDB(idx)
			p.storeHardwareVolume(db, idx > 0)
			if owner.NotifyVolume != nil {
				notifyCtx, cancel := context.WithTimeout(p.Context, time.Second)
				_ = owner.NotifyVolume(notifyCtx, db)
				cancel()
			}
		}
	}
}
