package jobs

import (
	"encoding/json"
	"media-decision/internal/protocol"
	"sync"
)

type Broker struct {
	mu   sync.RWMutex
	subs map[chan protocol.SSEEvent]struct{}
}

func NewBroker() *Broker { return &Broker{subs: map[chan protocol.SSEEvent]struct{}{}} }
func (b *Broker) Subscribe() (<-chan protocol.SSEEvent, func()) {
	c := make(chan protocol.SSEEvent, 128)
	b.mu.Lock()
	b.subs[c] = struct{}{}
	b.mu.Unlock()
	return c, func() {
		b.mu.Lock()
		if _, ok := b.subs[c]; ok {
			delete(b.subs, c)
			close(c)
		}
		b.mu.Unlock()
	}
}
func (b *Broker) Publish(e protocol.SSEEvent) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for c := range b.subs {
		select {
		case c <- e:
		default:
		}
	}
}
func Encode(e protocol.SSEEvent) []byte { b, _ := json.Marshal(e); return b }
