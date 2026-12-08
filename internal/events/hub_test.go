package events

import (
	"testing"
	"time"
)

func TestHubDeliversToEverySubscriber(t *testing.T) {
	h := NewHub()
	a, unsubA := h.Subscribe()
	b, unsubB := h.Subscribe()
	defer unsubA()
	defer unsubB()
	h.Publish([]byte("paid"))
	for _, ch := range []<-chan []byte{a, b} {
		select {
		case m := <-ch:
			if string(m) != "paid" {
				t.Fatalf("got %q", m)
			}
		case <-time.After(time.Second):
			t.Fatal("subscriber did not receive the message")
		}
	}
}

func TestSlowSubscriberIsDroppedNotBlocking(t *testing.T) {
	h := NewHub()
	slow, _ := h.Subscribe()
	fast, unsub := h.Subscribe()
	defer unsub()
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ { // far more than the buffer; slow never reads
			h.Publish([]byte("x"))
			<-fast
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("a slow subscriber blocked publishing")
	}
	if h.Subscribers() != 1 {
		t.Fatalf("subscribers = %d, want 1 (the slow one dropped)", h.Subscribers())
	}
	for range slow { // drained and closed
	}
}

func TestUnsubscribeTwiceIsSafe(t *testing.T) {
	h := NewHub()
	_, unsub := h.Subscribe()
	unsub()
	unsub()
	if h.Subscribers() != 0 {
		t.Fatal("subscriber not removed")
	}
}
