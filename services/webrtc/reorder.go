package webrtc

import (
	"time"

	"github.com/pion/rtp"
)

// maxPendingPackets bounds the reorder queue so a permanently missing sequence
// number cannot grow it without limit.
const maxPendingPackets = 2048

type pendingPacket struct {
	packet *rtp.Packet
	at     time.Time
}

// reorderBuffer holds a small window of RTP packets so a burst that arrives out
// of order from FFmpeg's loopback socket is emitted in sequence order. It is a
// single-goroutine value type owned by one forwarder.
type reorderBuffer struct {
	hold         time.Duration
	nextSeq      uint16
	initialized  bool
	emittedFirst bool
	pending      []pendingPacket
}

func newReorderBuffer(hold time.Duration) *reorderBuffer {
	return &reorderBuffer{hold: hold}
}

// reset clears buffered state on producer restart so a new RTP sequence space
// starts cleanly instead of waiting behind stale pre-restart sequence numbers.
func (b *reorderBuffer) reset() {
	b.pending = b.pending[:0]
	b.nextSeq = 0
	b.initialized = false
	b.emittedFirst = false
}

// push buffers a packet and returns the packets that are ready to emit in
// sequence order, along with whether any packet was force-released after its
// reorder hold window expired.
func (b *reorderBuffer) push(packet *rtp.Packet, now time.Time) ([]*rtp.Packet, bool) {
	clone := *packet
	clone.Payload = append([]byte(nil), packet.Payload...)
	if !b.initialized {
		b.pending = append(b.pending, pendingPacket{packet: &clone, at: now})
		// Hold the first packet until a neighbour arrives or the window
		// expires; an earlier neighbour arriving before the first emission
		// lowers nextSeq so it can be emitted ahead of this packet.
		b.nextSeq = clone.SequenceNumber
		b.initialized = true
		b.emittedFirst = false

		return nil, false
	}

	diff := int16(clone.SequenceNumber - b.nextSeq)
	// A sequence jump beyond maxSequenceGap indicates an unannounced producer
	// restart (a fresh random initial sequence number). Flush buffered packets
	// from the old run and rebase immediately instead of dropping up to 32k
	// packets behind nextSeq.
	if diff > maxSequenceGap || diff < -maxSequenceGap {
		ready := make([]*rtp.Packet, 0, len(b.pending)+1)
		for _, entry := range b.pending {
			ready = append(ready, entry.packet)
		}
		b.pending = b.pending[:0]
		ready = append(ready, &clone)
		b.nextSeq = clone.SequenceNumber + 1
		b.emittedFirst = true
		return ready, len(ready) > 1
	}

	if diff < 0 {
		if b.emittedFirst {
			// Packet arrived after its sequence slot was already emitted; drop
			// it rather than rewinding nextSeq.
			return nil, false
		}
		// Before the first packet has been released, accept an earlier neighbour
		// within maxSequenceGap and move nextSeq back to it.
		b.nextSeq = clone.SequenceNumber
	}

	b.insertSorted(pendingPacket{packet: &clone, at: now})

	ready := b.drain()
	// A missing packet would otherwise pin the queue until the next read
	// timeout, which never fires on a continuous stream. Release anything that
	// has waited longer than the window on every push as well.
	expired, forced := b.releaseExpired(now)
	if forced {
		ready = append(ready, expired...)
	}
	// Bound memory: never hold more than maxPendingPackets; drop lowest-seq
	// head entries and advance nextSeq monotonically.
	if len(b.pending) > maxPendingPackets {
		drop := len(b.pending) - maxPendingPackets
		b.pending = b.pending[drop:]
		if len(b.pending) > 0 {
			b.nextSeq = b.pending[0].packet.SequenceNumber
			b.emittedFirst = true
		}
	}

	return ready, forced
}

// insertSorted keeps b.pending ordered by ascending modular distance from
// b.nextSeq so drain() and releaseExpired() always pop the lowest sequence
// number first. Duplicate sequence numbers are ignored.
func (b *reorderBuffer) insertSorted(item pendingPacket) {
	dist := uint16(item.packet.SequenceNumber - b.nextSeq)
	pos := len(b.pending)
	for i := range b.pending {
		curDist := uint16(b.pending[i].packet.SequenceNumber - b.nextSeq)
		if curDist == dist {
			return
		}
		if dist < curDist {
			pos = i
			break
		}
	}
	b.pending = append(b.pending, pendingPacket{})
	copy(b.pending[pos+1:], b.pending[pos:])
	b.pending[pos] = item
}

func (b *reorderBuffer) hasExpired(now time.Time) bool {
	for i := range b.pending {
		if now.Sub(b.pending[i].at) >= b.hold {
			return true
		}
	}
	return false
}

// releaseExpired emits the lowest-sequence buffered packet whenever any packet
// in the queue has waited longer than the reorder window, then drains any newly
// contiguous packets in strict sequence order.
func (b *reorderBuffer) releaseExpired(now time.Time) ([]*rtp.Packet, bool) {
	var ready []*rtp.Packet
	forced := false
	for len(b.pending) > 0 && b.hasExpired(now) {
		head := b.pending[0]
		b.pending = b.pending[1:]
		ready = append(ready, head.packet)
		b.nextSeq = head.packet.SequenceNumber + 1
		b.emittedFirst = true
		forced = true
		ready = append(ready, b.drain()...)
	}

	return ready, forced
}

// flush releases packets once any buffered entry has waited longer than the
// reorder window, always emitting in sequence order.
func (b *reorderBuffer) flush(now time.Time) ([]*rtp.Packet, bool) {
	return b.releaseExpired(now)
}

func (b *reorderBuffer) drain() []*rtp.Packet {
	var ready []*rtp.Packet
	for len(b.pending) > 0 && b.pending[0].packet.SequenceNumber == b.nextSeq {
		ready = append(ready, b.pending[0].packet)
		b.pending = b.pending[1:]
		b.nextSeq++
		b.emittedFirst = true
	}

	return ready
}
