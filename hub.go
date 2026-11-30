package main

import (
	"encoding/json"
	"sync"
)

// Hub fans out real-time messages to every connected SSE client.
//
// Stream message types (Server-Sent Events):
//
//	event: init       {connected, recent[], telemetry}   once, on connect
//	(default message) McpActivityEvent                    every AI action
//	event: change     {topic}                             tasks/devices/... changed -> UI reloads that list
//	event: telemetry  Telemetry                           every few seconds while someone is watching
//	event: reminder   {id,title,due_at}                   a reminder became due
type Hub struct {
	mu      sync.RWMutex
	clients map[chan []byte]struct{}
	closed  bool
}

func NewHub() *Hub { return &Hub{clients: make(map[chan []byte]struct{})} }

// Subscribe registers a client. The returned channel is closed when the hub shuts down.
func (h *Hub) Subscribe() chan []byte {
	ch := make(chan []byte, 128)
	h.mu.Lock()
	if h.closed {
		close(ch)
	} else {
		h.clients[ch] = struct{}{}
	}
	h.mu.Unlock()
	return ch
}

func (h *Hub) Unsubscribe(ch chan []byte) {
	h.mu.Lock()
	if _, ok := h.clients[ch]; ok {
		delete(h.clients, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *Hub) Count() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return len(h.clients)
}

// FormatSSE encodes one SSE frame. An empty event name sends a default "message".
func FormatSSE(event string, payload any) []byte {
	data, err := json.Marshal(payload)
	if err != nil {
		data = []byte(`{}`)
	}
	buf := make([]byte, 0, len(data)+32)
	if event != "" {
		buf = append(buf, "event: "...)
		buf = append(buf, event...)
		buf = append(buf, '\n')
	}
	buf = append(buf, "data: "...)
	buf = append(buf, data...)
	buf = append(buf, '\n', '\n')
	return buf
}

// Publish sends to all clients without ever blocking: a client whose buffer is
// full (a stalled browser tab) just misses that frame instead of freezing the server.
func (h *Hub) Publish(event string, payload any) {
	frame := FormatSSE(event, payload)
	h.mu.RLock()
	defer h.mu.RUnlock()
	for ch := range h.clients {
		select {
		case ch <- frame:
		default:
		}
	}
}

// Changed tells dashboards that a collection changed so they refresh it live.
func (h *Hub) Changed(topic string) { h.Publish("change", map[string]string{"topic": topic}) }

func (h *Hub) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.closed = true
	for ch := range h.clients {
		close(ch)
		delete(h.clients, ch)
	}
}
