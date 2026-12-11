package session

import (
	"sync"

	"fardesk/internal/proto"
)

type inputFrameQueue struct {
	mu    sync.Mutex
	items []*proto.Frame
}

func (q *inputFrameQueue) push(frame *proto.Frame) {
	q.mu.Lock()
	n := len(q.items)
	if frame.Type == proto.InputMouseMove && n > 0 &&
		q.items[n-1].Chan == proto.ChanInput &&
		q.items[n-1].Type == proto.InputMouseMove {
		q.items[n-1] = frame
	} else {
		q.items = append(q.items, frame)
	}
	q.mu.Unlock()
}

func (q *inputFrameQueue) pop() *proto.Frame {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.items) == 0 {
		return nil
	}
	frame := q.items[0]
	q.items[0] = nil
	q.items = q.items[1:]
	return frame
}

func (q *inputFrameQueue) clear() {
	q.mu.Lock()
	q.items = nil
	q.mu.Unlock()
}
