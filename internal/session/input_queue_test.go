package session

import (
	"testing"

	"fardesk/internal/proto"
)

func TestInputFrameQueueCoalescesOnlyAdjacentMouseMoves(t *testing.T) {
	var q inputFrameQueue
	move := func(x byte) *proto.Frame {
		return &proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseMove, Payload: []byte{x}}
	}
	down := &proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseButton, Payload: []byte{0, 1}}
	up := &proto.Frame{Chan: proto.ChanInput, Type: proto.InputMouseButton, Payload: []byte{0, 0}}

	q.push(move(1))
	q.push(move(2))
	q.push(down)
	q.push(move(3))
	q.push(move(4))
	q.push(up)

	got := []*proto.Frame{q.pop(), q.pop(), q.pop(), q.pop()}
	if got[0].Payload[0] != 2 || got[1] != down || got[2].Payload[0] != 4 || got[3] != up {
		t.Fatalf("unexpected input order/coalescing: %#v", got)
	}
	if q.pop() != nil {
		t.Fatal("queue should be empty")
	}
}

func TestInputFrameQueueClear(t *testing.T) {
	var q inputFrameQueue
	q.push(&proto.Frame{Chan: proto.ChanInput, Type: proto.InputKey, Payload: []byte{0, 1}})
	q.clear()
	if q.pop() != nil {
		t.Fatal("cleared queue returned a frame")
	}
}
