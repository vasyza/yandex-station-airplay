// The shared player grants one session ownership; it never writes global ALSA controls.
package audio

import (
	"context"
	"fmt"
	"github.com/vasyza/yandex-station-airplay/codec"
	"github.com/vasyza/yandex-station-airplay/ptp"
	"log"
	"math"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

type Player struct {
	Logger         *log.Logger
	Context        context.Context
	Output         codec.OutputOptions
	Clock          *ptp.VirtualClock
	OutputDelay    time.Duration
	RealtimeBuffer time.Duration
	BindIP         string
	Timing         *ptp.Server
	mu             sync.Mutex
	owner          *Server
	claimID        uint64
	gain           atomic.Uint64
	volume         atomic.Uint64
	lastAudible    atomic.Int64
	hwVolume       *androidVolumeController
}

func NewPlayer(ctx context.Context, clock *ptp.VirtualClock, opts codec.OutputOptions) *Player {
	p := &Player{Logger: log.Default(), Context: ctx, Clock: clock, Output: opts, OutputDelay: 160 * time.Millisecond}
	p.SetVolume(-20)
	return p
}
func (p *Player) claim(s *Server) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owner != nil && p.owner != s {
		return fmt.Errorf("another sender owns audio")
	}
	if p.owner != s {
		p.claimID++
		p.owner = s
	}
	if p.Timing != nil {
		p.Timing.Bind(s, []net.IP{s.PeerIP})
	}
	return nil
}
func (p *Player) release(s *Server) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owner == s {
		if p.Timing != nil {
			p.Timing.Clear(s)
		}
		p.owner = nil
		p.lastAudible.Store(0)
	}
}

func (p *Player) markAudible(now time.Time) {
	p.lastAudible.Store(now.UnixNano())
}

func (p *Player) clearAudible() {
	p.lastAudible.Store(0)
}

// Audible reports whether non-silent PCM audio was decoded within window.
// CoreAudio system AirPlay keeps streaming all-zero frames while paused, so
// transport-level Playing alone cannot distinguish pause from active music.
func (p *Player) Audible(window time.Duration) bool {
	ns := p.lastAudible.Load()
	if ns == 0 {
		return false
	}
	return time.Since(time.Unix(0, ns)) <= window
}
func (p *Player) storeHardwareVolume(db float64, audible bool) {
	p.volume.Store(math.Float64bits(db))
	gain := 0.0
	if audible {
		gain = 1.0
	}
	p.gain.Store(math.Float64bits(gain))
}

// EnableAndroidHardwareVolume opts into bidirectional synchronization with
// Android AudioService STREAM_MUSIC when running on an Android device.
func (p *Player) EnableAndroidHardwareVolume() bool {
	p.mu.Lock()
	if p.hwVolume == nil {
		p.hwVolume = newAndroidVolumeController(p)
	}
	hw := p.hwVolume
	p.mu.Unlock()
	return hw != nil
}

func (p *Player) SyncHardwareVolume() bool {
	p.mu.Lock()
	hw := p.hwVolume
	p.mu.Unlock()
	if hw == nil {
		return false
	}
	return hw.syncFromHardware(p)
}

func (p *Player) SetVolume(db float64) {
	p.mu.Lock()
	hw := p.hwVolume
	p.mu.Unlock()
	if hw != nil {
		idx := dbToAndroidVolume(db)
		p.storeHardwareVolume(db, idx > 0)
		hw.scheduleSet(idx)
		return
	}
	p.volume.Store(math.Float64bits(db))
	p.gain.Store(math.Float64bits(codec.LinearVolume(db)))
}
func (p *Player) Gain() float64 { return math.Float64frombits(p.gain.Load()) }

func (p *Player) Volume() float64 { return math.Float64frombits(p.volume.Load()) }

// Current returns the sender that owns this player's audio, if any.
func (p *Player) Current() *Server {
	owner, _ := p.Ownership()
	return owner
}

// Ownership returns the audio owner and its claim generation together. Releasing
// audio keeps the generation, so control may survive a partial teardown. A later
// claim advances it even when that sender releases audio before the next query.
func (p *Player) Ownership() (*Server, uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.owner, p.claimID
}

func (p *Player) PlaybackState() (connected, playing bool) {
	s := p.Current()
	if s == nil {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	connected = s.started && s.ctx.Err() == nil
	return connected, connected && s.playing
}

func (p *Player) SetVolumeFor(s *Server, db float64) bool {
	p.mu.Lock()
	if p.owner != s {
		p.mu.Unlock()
		return false
	}
	hw := p.hwVolume
	p.mu.Unlock()
	if hw != nil {
		idx := dbToAndroidVolume(db)
		p.storeHardwareVolume(db, idx > 0)
		hw.scheduleSet(idx)
		return true
	}
	p.volume.Store(math.Float64bits(db))
	p.gain.Store(math.Float64bits(codec.LinearVolume(db)))
	return true
}
func (p *Player) SetTimingPeers(s *Server, peers []net.IP, id uint64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.owner == s && p.Timing != nil {
		p.Timing.SetPeers(s, peers, id)
	}
}

func (p *Player) Logf(format string, args ...any) {
	logger := p.Logger
	if logger == nil {
		logger = log.Default()
	}
	logger.Printf(format, args...)
}
