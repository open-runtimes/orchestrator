package emitter

import (
	"sync"
	"sync/atomic"
	"testing"
)

func TestEmitReachesEveryListenerInOrder(t *testing.T) {
	var e Emitter[int]
	var got []string
	e.Register(func(v int) { got = append(got, "a") })
	e.Register(func(v int) { got = append(got, "b") })

	e.Emit(1)

	if len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("listeners ran as %v, want [a b]", got)
	}
}

// A job watcher can emit (re-sending terminal callbacks) from its informer as
// soon as it starts, while its owner is still registering listeners. Run with
// -race: registering while another goroutine emits must not race.
func TestRegisterWhileEmitting(t *testing.T) {
	var e Emitter[int]
	var seen atomic.Int64
	e.Register(func(int) { seen.Add(1) })

	stop, emitting := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		e.Emit(1)
		close(emitting)
		for {
			select {
			case <-stop:
				return
			default:
				e.Emit(1)
			}
		}
	})
	<-emitting
	for range 100 {
		e.Register(func(int) {})
	}
	close(stop)
	wg.Wait()

	if seen.Load() == 0 {
		t.Error("the first listener saw nothing")
	}
}
