package ptp

import (
	"net"
	"testing"
	"time"

	wire "github.com/albanseurat/go-ptp"
)

func feedPTPExchange(t *testing.T, s *Server, ip net.IP, id uint64, seq uint16, masterBase time.Time, offset, delay time.Duration) {
	t.Helper()
	// Forward: master sends at masterBase; local receives at clock-equivalent masterBase + offset + delay.
	// Reverse: local sends DelayReq at localReq; master receives at localReq - offset + delay.
	// Set measurements via processPacket for Sync, then populate FollowUp/DelayReq, then processPacket DelResp.
	src := &net.UDPAddr{IP: ip, Port: 319}
	// Choose localSync so s.clock.At(localSync) == masterBase + offset + delay.
	localSync := s.clock.base.Add(masterBase.Sub(time.Unix(0, 0)) + s.clock.offset + offset + delay)
	s.processPacket(serverMsg{
		LocalTimeStamp: localSync,
		Msg: &wire.SyncMsg{
			Header: wire.Header{
				MessageType:   wire.SyncMsgType,
				VersionPTP:    wire.Version2,
				SequenceID:    seq,
				ClockIdentity: id,
				PortNumber:    1,
			},
		},
		Src:           src,
		ClockIdentity: id,
	})
	s.measurements.addFollowUp(seq, masterBase)
	localReq := s.clock.At(localSync.Add(5 * time.Millisecond))
	s.measurements.addDelayReq(seq, localReq)
	resp := &wire.DelRespMsg{
		Header: wire.Header{
			MessageType:   wire.DelayRespMsgType,
			VersionPTP:    wire.Version2,
			SequenceID:    seq,
			ClockIdentity: id,
			PortNumber:    1,
		},
		// clientToServerDiff = ReceiveTimestamp - localReq = -offset + delay
		ReceiveTimestamp:       localReq.Add(-offset + delay),
		RequestingPortIdentity: s.identity,
		RequestingPortID:       1,
	}
	s.processPacket(serverMsg{
		LocalTimeStamp: localSync.Add(5*time.Millisecond + delay),
		Msg:            resp,
		Src:            &net.UDPAddr{IP: ip, Port: 320},
		ClockIdentity:  id,
	})
}

func TestPTPRejectsIsolatedWiFiDelaySpike(t *testing.T) {
	clock := NewVirtualClock(0)
	s := &Server{
		clock:        clock,
		identity:     0x1122334455667788,
		measurements: newMeasurements(),
	}
	ip := net.ParseIP("192.168.1.10")
	owner := new(int)
	s.Bind(owner, []net.IP{ip})
	masterBase := time.Unix(1000, 0)

	// Initial lock with normal 1ms LAN delay.
	feedPTPExchange(t, s, ip, 0xaaaa, 1, masterBase, 50*time.Millisecond, time.Millisecond)
	lockedOffset := clock.offset
	if lockedOffset == 0 {
		t.Fatal("initial PTP sample did not update virtual clock")
	}

	// Single Wi-Fi power-save spike (105ms delay, +100ms bogus offset) must be ignored.
	feedPTPExchange(t, s, ip, 0xaaaa, 2, masterBase.Add(time.Second), 100*time.Millisecond, 105*time.Millisecond)
	if clock.offset != lockedOffset {
		t.Fatalf("isolated Wi-Fi delay spike shifted clock: got %v, want %v", clock.offset, lockedOffset)
	}

	// Four consecutive high-delay samples represent a genuine path change and are accepted.
	for i := uint16(3); i <= 6; i++ {
		feedPTPExchange(t, s, ip, 0xaaaa, i, masterBase.Add(time.Duration(i)*time.Second), 20*time.Millisecond, 40*time.Millisecond)
	}
	if clock.offset == lockedOffset {
		t.Fatal("sustained high-delay path change was never accepted")
	}
}
