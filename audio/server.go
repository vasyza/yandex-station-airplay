// AirPlay 2 audio playout. Buffered TCP framing derives from goplay2.
package audio

import (
	"context"
	"encoding/binary"
	"fmt"
	"github.com/vasyza/yandex-station-airplay/codec"
	"io"
	"math"
	"net"
	"sync"
	"time"
)

type sequenceRange struct{ from, until uint32 }
type Server struct {
	RemoteControl                func(context.Context, string) error
	RemoteAvailable              func() bool
	NotifyVolume                 func(context.Context, float64) error
	player                       *Player
	ctx                          context.Context
	cancel                       context.CancelFunc
	rate                         int
	sharedKey                    []byte
	PeerIP                       net.IP
	mu                           sync.Mutex
	listener                     net.Listener
	realtime                     *realtimeState
	conn                         net.Conn
	output                       *codec.Output
	playing, started, haveAnchor bool
	generation                   uint64
	anchorRTP                    uint32
	timingClockID, anchorClockID uint64
	anchorTime                   time.Time // network clock, converted afresh as PTP converges
	discarded                    []sequenceRange
	buffer                       *Buffer
	wake                         chan struct{}
	inputDone, done              chan struct{}
	once                         sync.Once
}

func NewServer(p *Player) *Server {
	ctx, cancel := context.WithCancel(p.Context)
	return &Server{player: p, ctx: ctx, cancel: cancel, rate: 44100, buffer: NewBuffer(128), wake: make(chan struct{}, 1), inputDone: make(chan struct{}), done: make(chan struct{})}
}
func (s *Server) Setup(key []byte, rate int) (int, error) {
	if len(key) != 32 || (rate != 44100 && rate != 48000) {
		return 0, fmt.Errorf("unsupported audio key/format")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if s.started {
		return 0, fmt.Errorf("stream already set up")
	}
	if err := s.player.claim(s); err != nil {
		return 0, err
	}
	l, err := net.Listen("tcp4", net.JoinHostPort(s.player.BindIP, "0"))
	if err != nil {
		s.player.release(s)
		return 0, err
	}
	s.rate = rate
	s.sharedKey = append([]byte(nil), key...)
	s.listener = l
	s.started = true
	go s.receive(l)
	go s.play()
	return l.Addr().(*net.TCPAddr).Port, nil
}
func (s *Server) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}
func (s *Server) receive(l net.Listener) {
	defer close(s.inputDone)
	if tl, ok := l.(*net.TCPListener); ok {
		tl.SetDeadline(time.Now().Add(30 * time.Second))
	}
	var c net.Conn
	for {
		var err error
		c, err = l.Accept()
		if err != nil {
			if s.ctx.Err() == nil {
				s.player.Logf("audio accept: %v", err)
			}
			s.Close()
			return
		}
		if s.PeerIP == nil || c.RemoteAddr().(*net.TCPAddr).IP.Equal(s.PeerIP) {
			break
		}
		c.Close()
	}
	l.Close()
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.mu.Unlock()
		c.Close()
		return
	}
	s.conn = c
	s.mu.Unlock()
	defer c.Close()
	for {
		// The authenticated control connection owns lifetime, including long pauses.
		raw, err := ReadPacket(c)
		if err != nil {
			if err != io.EOF && s.ctx.Err() == nil {
				s.player.Logf("audio input: %v", err)
				s.Close()
			}
			return
		}
		// Authenticate before queueing; decode only at playout, so a flush cannot
		// leave predecoded samples or overlap history from the old timeline.
		f, err := ParseFrame(s.sharedKey, raw)
		if err != nil {
			s.player.Logf("audio input: %v", err)
			s.Close()
			return
		}
		if err = s.enqueue(f); err != nil {
			return
		}
	}
}
func (s *Server) enqueue(f *PCMFrame) error {
	for {
		if err := s.ctx.Err(); err != nil {
			return err
		}
		changed := s.buffer.Changed()
		s.mu.Lock()
		if s.haveAnchor && int32(f.Timestamp-s.anchorRTP) < 0 {
			s.mu.Unlock()
			return nil
		}
		skip := false
		for _, r := range s.discarded {
			if sequenceInRange(f.SequenceNumber, r.from, r.until) {
				skip = true
				break
			}
		}
		if skip {
			s.mu.Unlock()
			return nil
		}
		// TCP media sequence numbers advance monotonically modulo 24 bits.
		ranges := s.discarded[:0]
		for _, r := range s.discarded {
			if !sequenceAfter(f.SequenceNumber, r.until) {
				ranges = append(ranges, r)
			}
		}
		s.discarded = ranges
		ok := s.buffer.TryPush(f)
		s.mu.Unlock()
		if ok {
			return nil
		}
		select {
		case <-s.ctx.Done():
			return s.ctx.Err()
		case <-changed:
		}
	}
}
func (s *Server) SetRateAnchorTime(rtp uint32, network time.Time) {
	s.mu.Lock()
	before := s.buffer.Len()
	s.buffer.TrimBefore(rtp)
	reset := !s.playing || s.buffer.Len() != before
	var old *codec.Output
	if reset {
		s.generation++
		old = s.output
		s.output = nil
	}
	s.anchorRTP = rtp
	s.anchorTime = network
	s.anchorClockID = s.timingClockID
	s.haveAnchor = true
	s.playing = true
	s.mu.Unlock()
	if old != nil {
		old.Close()
	}
	s.signal()
}
func (s *Server) SetTimingPeers(peers []net.IP, id uint64) {
	s.mu.Lock()
	s.timingClockID = id
	s.mu.Unlock()
	all := append([]net.IP{s.PeerIP}, peers...)
	s.player.SetTimingPeers(s, all, id)
}
func (s *Server) SetRate0() {
	s.mu.Lock()
	s.playing = false
	s.generation++
	old := s.output
	s.output = nil
	s.mu.Unlock()
	s.player.clearAudible()
	if old != nil {
		old.Close()
	}
	s.signal()
}
func (s *Server) Flush(from, until uint64) {
	s.mu.Lock()
	s.generation++
	s.discarded = append(s.discarded, sequenceRange{uint32(from), uint32(until)})
	s.buffer.Flush(uint32(from), uint32(until))
	old := s.output
	s.output = nil
	overflow := len(s.discarded) > 64
	s.mu.Unlock()
	s.player.clearAudible()
	if old != nil {
		old.Close()
	}
	if overflow {
		s.Close()
	}
	s.signal()
}
func (s *Server) Teardown() { s.Close() }
func (s *Server) Close() {
	s.once.Do(func() {
		s.cancel()
		s.mu.Lock()
		l, c, old, realtime := s.listener, s.conn, s.output, s.realtime
		s.output = nil
		if !s.started {
			close(s.done)
		}
		s.mu.Unlock()
		if l != nil {
			l.Close()
		}
		if c != nil {
			c.Close()
		}
		if realtime != nil {
			realtime.data.Close()
			realtime.control.Close()
		}
		if old != nil {
			old.Close()
		}
		s.player.release(s)
		s.signal()
	})
}
func (s *Server) Done() <-chan struct{} { return s.done }

type frameDecoder interface{ Decode([]byte) ([]byte, error) }

func (s *Server) newDecoder() (frameDecoder, error) {
	if s.realtime != nil {
		return codec.NewAlacDecoder()
	}
	d := codec.NewAacDecoder()
	asc := []byte{0x12, 0x10}
	if s.rate == 48000 {
		asc = []byte{0x11, 0x90}
	}
	if err := d.InitRaw(asc); err != nil {
		return nil, err
	}
	return d, nil
}
func (s *Server) play() {
	defer close(s.done)
	defer s.Close()
	var decoder frameDecoder
	var epoch uint64 = math.MaxUint64
	var lastSeq, lastTimestamp uint32
	var lastSamples int
	sequenceMask := uint32(0xffffff)
	if s.realtime != nil {
		sequenceMask = 0xffff
	}
	haveSeq := false
	nextTimingLog := time.Time{}
	for {
		if s.ctx.Err() != nil {
			return
		}
		s.mu.Lock()
		playing, gen, anchor, anchorRTP, clockID := s.playing, s.generation, s.anchorTime, s.anchorRTP, s.anchorClockID
		s.mu.Unlock()
		if !playing {
			select {
			case <-s.ctx.Done():
				return
			case <-s.wake:
			}
			continue
		}
		changed := s.buffer.Changed()
		f := s.buffer.Peek()
		if f == nil {
			select {
			case <-s.ctx.Done():
				return
			case <-s.wake:
			case <-changed:
			case <-s.inputDone:
				if s.buffer.Len() == 0 {
					s.drainOutput()
					return
				}
			}
			continue
		}
		now, known := s.player.Clock.NowForTimeline(clockID)
		if !known {
			timer := time.NewTimer(100 * time.Millisecond)
			select {
			case <-timer.C:
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-s.wake:
				timer.Stop()
			}
			continue
		}
		delay := s.player.OutputDelay
		if s.realtime != nil && s.player.RealtimeBuffer > 0 {
			delay = 0
		}
		until := anchor.Sub(now) + time.Duration(int64(int32(f.Timestamp-anchorRTP)))*time.Second/time.Duration(s.rate) - delay
		if until > 0 {
			if until > time.Second && time.Now().After(nextTimingLog) {
				s.player.Logf("audio timing wait=%v queued=%d frame=%d anchor=%d anchor_sec=%d clock_sec=%d", until.Truncate(time.Millisecond), s.buffer.Len(), f.Timestamp, anchorRTP, anchor.Unix(), now.Unix())
				nextTimingLog = time.Now().Add(5 * time.Second)
			}
			timer := time.NewTimer(min(until, 100*time.Millisecond))
			select {
			case <-timer.C:
			case <-s.ctx.Done():
				timer.Stop()
				return
			case <-s.wake:
				timer.Stop()
			}
			continue
		}
		s.mu.Lock()
		valid := s.playing && s.generation == gen && s.buffer.Peek() == f
		if valid && s.realtime != nil {
			s.realtime.floor = f.Timestamp
			s.realtime.haveFloor = true
		}
		s.mu.Unlock()
		if !valid {
			continue
		}
		if decoder == nil || epoch != gen || (s.realtime == nil && haveSeq && (lastSeq+1)&sequenceMask != f.SequenceNumber) {
			var err error
			decoder, err = s.newDecoder()
			if err != nil {
				s.player.Logf("audio decoder: %v", err)
				return
			}
			epoch = gen
			haveSeq = false
		}
		pcm, err := decoder.Decode(f.encodedData)
		if err != nil {
			s.player.Logf("audio decode: sequence=%d timestamp=%d bytes=%d rate=%d: %v", f.SequenceNumber, f.Timestamp, len(f.encodedData), s.rate, err)
			return
		}
		s.mu.Lock()
		if !s.playing || s.generation != gen || s.buffer.Peek() != f || s.ctx.Err() != nil {
			s.mu.Unlock()
			continue
		}
		if len(pcm) == 0 {
			// Empty AAC packets advance transport sequencing, not audio samples.
			// Keep decoder history and avoid opening the native output for them.
			s.buffer.Pop()
			lastSeq, lastTimestamp = f.SequenceNumber, f.Timestamp
			lastSamples, haveSeq = 0, true
			s.mu.Unlock()
			continue
		}
		if s.output == nil {
			opts := s.player.Output
			opts.Rate = s.rate
			o, err := codec.OpenOutput(s.ctx, opts)
			if err != nil {
				s.mu.Unlock()
				s.player.Logf("audio output: %v", err)
				return
			}
			s.output = o
		}
		output := s.output
		s.mu.Unlock()
		packetSamples := len(pcm) / 4
		if pcmAudible(pcm) {
			s.player.markAudible(time.Now())
		}
		// Keep RTP time when a small UDP gap could not be retransmitted.
		if s.realtime != nil && haveSeq {
			gap := int32(f.Timestamp - (lastTimestamp + uint32(lastSamples)))
			if gap > 0 && gap <= int32(s.rate/4) {
				pcm = append(make([]byte, int(gap)*4), pcm...)
			}
		}
		gain := s.player.Gain()
		if gain == 0 {
			clear(pcm)
		} else if gain != 1 {
			for i := 0; i < len(pcm); i += 2 {
				v := int16(binary.LittleEndian.Uint16(pcm[i:]))
				binary.LittleEndian.PutUint16(pcm[i:], uint16(int16(math.Round(float64(v)*gain))))
			}
		}
		_, err = output.Write(pcm)
		s.mu.Lock()
		stale := s.generation != gen || !s.playing
		if err == nil && !stale && s.buffer.Peek() == f {
			s.buffer.Pop()
			lastSeq = f.SequenceNumber
			lastTimestamp = f.Timestamp
			lastSamples = packetSamples
			haveSeq = true
		}
		s.mu.Unlock()
		if err != nil && !stale {
			if s.ctx.Err() == nil {
				s.player.Logf("audio output: %v", err)
			}
			return
		}
	}
}
func (s *Server) drainOutput() {
	s.mu.Lock()
	o := s.output
	s.mu.Unlock()
	if o == nil {
		return
	}
	ctx, cancel := context.WithTimeout(s.ctx, 2*time.Second)
	defer cancel()
	if err := o.Drain(ctx); err != nil && s.ctx.Err() == nil {
		s.player.Logf("audio drain: %v", err)
	}
}

// Wait joins both stream workers after Close; it does not initiate shutdown.
func (s *Server) Wait() {
	<-s.done
	s.mu.Lock()
	started := s.started
	s.mu.Unlock()
	if started {
		<-s.inputDone
	}
}

func (s *Server) Context() context.Context { return s.ctx }

func pcmAudible(pcm []byte) bool {
	// Peak >= 32 (~-60 dBFS) distinguishes active audio from CoreAudio idle silence/dither.
	for i := 0; i+1 < len(pcm); i += 2 {
		v := int16(binary.LittleEndian.Uint16(pcm[i:]))
		if v >= 32 || v <= -32 {
			return true
		}
	}
	return false
}
