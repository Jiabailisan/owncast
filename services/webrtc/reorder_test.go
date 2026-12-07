package webrtc

import (
	"testing"
	"time"

	"github.com/pion/rtp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func queuedPacket(seq uint16) *rtp.Packet {
	return &rtp.Packet{Header: rtp.Header{Version: 2, SequenceNumber: seq, Timestamp: uint32(seq) * 3000}}
}

func TestReorderBufferEmitsInOrder(t *testing.T) {
	buffer := newReorderBuffer(100 * time.Millisecond)
	now := time.Now()

	ready, _ := buffer.push(queuedPacket(10), now)
	assert.Empty(t, ready, "first packet is held until a neighbour arrives")

	ready, _ = buffer.push(queuedPacket(12), now)
	require.Len(t, ready, 1)
	assert.EqualValues(t, 10, ready[0].SequenceNumber)

	ready, _ = buffer.push(queuedPacket(11), now)
	require.Len(t, ready, 2)
	assert.EqualValues(t, 11, ready[0].SequenceNumber)
	assert.EqualValues(t, 12, ready[1].SequenceNumber)
}

func TestReorderBufferFlushesStalledPacket(t *testing.T) {
	buffer := newReorderBuffer(50 * time.Millisecond)
	now := time.Now()

	ready, _ := buffer.push(queuedPacket(10), now)
	assert.Empty(t, ready)

	ready, forced := buffer.flush(now.Add(60 * time.Millisecond))
	require.Len(t, ready, 1)
	assert.True(t, forced)
	assert.EqualValues(t, 10, ready[0].SequenceNumber)
}

func TestReorderBufferFirstPacketReorderAndOutOfOrderExpiry(t *testing.T) {
	buffer := newReorderBuffer(50 * time.Millisecond)
	now := time.Now()

	// Earlier neighbour arriving before first emit is placed ahead of first packet.
	ready, _ := buffer.push(queuedPacket(101), now)
	assert.Empty(t, ready)
	ready, _ = buffer.push(queuedPacket(100), now.Add(time.Millisecond))
	require.Len(t, ready, 2)
	assert.EqualValues(t, 100, ready[0].SequenceNumber)
	assert.EqualValues(t, 101, ready[1].SequenceNumber)

	// Missing seq 102: arrive 104@t0, 103@t0+1ms, 105@t0+2ms.
	// On expiry at t0+55ms, must emit 103, 104, 105 strictly in order without rewinding nextSeq.
	t0 := now.Add(10 * time.Millisecond)
	ready, forced := buffer.push(queuedPacket(104), t0)
	assert.Empty(t, ready)
	assert.False(t, forced)
	ready, _ = buffer.push(queuedPacket(103), t0.Add(time.Millisecond))
	assert.Empty(t, ready)
	ready, _ = buffer.push(queuedPacket(105), t0.Add(2*time.Millisecond))
	assert.Empty(t, ready)

	ready, forced = buffer.push(queuedPacket(106), t0.Add(60*time.Millisecond))
	assert.True(t, forced)
	require.Len(t, ready, 4)
	assert.EqualValues(t, 103, ready[0].SequenceNumber)
	assert.EqualValues(t, 104, ready[1].SequenceNumber)
	assert.EqualValues(t, 105, ready[2].SequenceNumber)
	assert.EqualValues(t, 106, ready[3].SequenceNumber)

	// Heuristic restart (large backward jump) must not blackhole packets.
	ready, _ = buffer.push(queuedPacket(50000), t0.Add(70*time.Millisecond))
	require.Len(t, ready, 1)
	assert.EqualValues(t, 50000, ready[0].SequenceNumber)
}
