// Package emitter provides a generic fan-out event emitter.
package emitter

import "sync"

// Emitter fans out events of type T to all registered listeners.
type Emitter[T any] struct {
	mu        sync.RWMutex
	listeners []func(T)
}

// Register adds a listener. Register listeners before whatever emits through
// the emitter starts, or they miss what it emits first: a job watcher re-sends
// recent terminal events as soon as it starts. Registering later is safe, and
// the listener sees the events emitted after it.
func (e *Emitter[T]) Register(fn func(T)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.listeners = append(e.listeners, fn)
}

// Emit sends the event to all registered listeners. The listeners run outside
// the lock, so one may register another without deadlocking.
func (e *Emitter[T]) Emit(event T) {
	e.mu.RLock()
	listeners := e.listeners
	e.mu.RUnlock()
	for _, l := range listeners {
		l(event)
	}
}
