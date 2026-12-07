package events

import (
	"log"
	"sync"
)

// EventBus provides decoupled post-transfer event dispatching for downstream subscribers.
type Handler func(payload any)

type EventBus struct {
	mu        sync.RWMutex
	listeners map[string][]Handler
}

var (
	once     sync.Once
	instance *EventBus
)

func GetBus() *EventBus {
	once.Do(func() {
		instance = &EventBus{listeners: make(map[string][]Handler)}
		instance.Subscribe("transfer.completed", func(p any) {
			log.Printf("[EventBus] transfer.completed: %+v", p)
		})
	})
	return instance
}

func (b *EventBus) Subscribe(event string, h Handler) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.listeners[event] = append(b.listeners[event], h)
}

func (b *EventBus) Publish(event string, payload any) {
	b.mu.RLock()
	handlers := b.listeners[event]
	b.mu.RUnlock()
	for _, h := range handlers {
		h(payload)
	}
}
