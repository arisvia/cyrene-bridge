package panel

import (
	"sync"
	"testing"
)

// After Close, a new subscriber must be refused: otherwise a request arriving
// during shutdown gets a channel nobody will ever close, and its handler holds
// http.Server.Shutdown open until the timeout.
func TestBroadcasterRefusesSubscribersAfterClose(t *testing.T) {
	b := NewBroadcaster()
	ch, cancel := b.Subscribe()
	if ch == nil || cancel == nil {
		t.Fatal("Subscribe before Close returned nil")
	}
	b.Close()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("Close did not close the existing subscriber's channel")
		}
	default:
		t.Fatal("Close left the existing subscriber's channel open")
	}

	ch2, cancel2 := b.Subscribe()
	if ch2 != nil || cancel2 != nil {
		t.Fatal("Subscribe after Close returned a usable subscriber")
	}
	// Close is idempotent, and cancel after Close must not panic.
	b.Close()
	cancel()
}

func TestBroadcasterDropsSlowSubscriber(t *testing.T) {
	b := NewBroadcaster()
	ch, cancel := b.Subscribe()
	defer cancel()
	if ch == nil {
		t.Fatal("Subscribe returned nil")
	}
	// Publish far more than the channel buffer without reading: the publisher
	// must not block, and the subscriber must be dropped.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			b.Publish("test", map[string]int{"i": i})
		}
		close(done)
	}()
	<-done

	drained := 0
	for range ch {
		drained++
	}
	if drained > 16 {
		t.Errorf("subscriber kept %d events; the buffer is 16, so it was not dropped", drained)
	}
}

func TestBroadcasterRespectsSubscriberLimit(t *testing.T) {
	b := NewBroadcaster()
	var cancels []func()
	for i := range maxSubscribers {
		ch, cancel := b.Subscribe()
		if ch == nil {
			t.Fatalf("Subscribe #%d returned nil below the limit", i)
		}
		cancels = append(cancels, cancel)
	}
	if ch, _ := b.Subscribe(); ch != nil {
		t.Error("Subscribe succeeded past the limit")
	}
	for _, cancel := range cancels {
		cancel()
	}
	if ch, cancel := b.Subscribe(); ch == nil || cancel == nil {
		t.Error("a slot freed by cancel was not reusable")
	}
}

// Publish, Subscribe, cancel and Close must be safe to interleave.
func TestBroadcasterConcurrentUse(t *testing.T) {
	b := NewBroadcaster()
	var wg sync.WaitGroup
	for range 20 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			if ch, cancel := b.Subscribe(); ch != nil {
				for range ch {
				}
				cancel()
			}
		}()
		go func() {
			defer wg.Done()
			for j := range 20 {
				b.Publish("test", j)
			}
		}()
		go func() {
			defer wg.Done()
			for range 5 {
				b.Close()
			}
		}()
	}
	wg.Wait()
}
