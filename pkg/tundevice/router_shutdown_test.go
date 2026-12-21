package tundevice

import (
	"bytes"
	"io"
	"testing"
	"time"
)

func TestLatePumpRegistration(t *testing.T) {
	for _, shutdown := range []bool{true, false} {
		r := New(nil, nil)
		r.retireGrace = 0
		flow := newPeerFlow(newFakeFlowStream(), "remote", "remote", []string{testPeerV4})
		r.installFlow(flow)
		if shutdown {
			r.Close()
		} else {
			r.retireFlow(flow, "superseded")
		}
		r.ensurePump(flow)
		r.pumps.Wait()
		if flow.pumped.Load() {
			t.Errorf("late pump started (shutdown=%v)", shutdown)
		}
	}
}

type closeUntilResetStream struct{ *fakeFlowStream }

func (s *closeUntilResetStream) Close() error {
	<-s.dead
	return nil
}

func TestRetireGraceCoversBlockedClose(t *testing.T) {
	r := New(nil, nil)
	r.retireGrace = 10 * time.Millisecond
	s := &closeUntilResetStream{newFakeFlowStream()}
	defer s.Reset()
	flow := newPeerFlow(s, "remote", "remote", []string{testPeerV4})
	r.installFlow(flow)
	done := make(chan struct{})
	go func() {
		r.retireFlow(flow, "blocked close")
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Reset not scheduled before blocking Close")
	}
}

type finalPacketStream struct {
	*fakeFlowStream
	packet []byte
}

func (s *finalPacketStream) Read(buf []byte) (int, error) {
	n := copy(buf, s.packet)
	s.packet = nil
	return n, io.EOF
}

func TestPumpDeliversFinalPacketWithEOF(t *testing.T) {
	d := &recordingDevice{}
	r := New(d, nil)
	r.retireGrace = 0
	pkt := buildIPv4([4]byte{10, 7, 0, 3}, [4]byte{10, 7, 0, 2}, []byte("last packet"))
	s := &finalPacketStream{newFakeFlowStream(), pkt}
	flow := newPeerFlow(s, "remote", "remote", []string{testPeerV4})
	r.installFlow(flow)
	r.pumpFromStream(flow)
	if got := d.snapshot(); len(got) != 1 || !bytes.Equal(got[0], pkt) {
		t.Fatalf("delivered %d packets, want the final packet", len(got))
	}
}
