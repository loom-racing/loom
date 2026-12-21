package bus

import "testing"

func TestPublishSnapshotAndGet(t *testing.T) {
	b := New()
	b.Publish(Update{Name: "car.rpm", Value: 3000}, Update{Name: "car.speed", Value: 20})
	b.Set("car.rpm", 3500)

	if u, ok := b.Get("car.rpm"); !ok || u.Value != 3500 {
		t.Fatalf("Get car.rpm = %v %v, want 3500", u, ok)
	}
	snap := b.Snapshot()
	if len(snap) != 2 || snap[0].Name != "car.rpm" || snap[1].Name != "car.speed" {
		t.Fatalf("Snapshot = %+v", snap)
	}
	if got := b.Snapshot("car.s*"); len(got) != 1 || got[0].Name != "car.speed" {
		t.Fatalf("Snapshot(car.s*) = %+v", got)
	}
}

func TestSubscribeFiltersByPattern(t *testing.T) {
	b := New()
	s := b.Subscribe(4, "car.*")
	defer s.Close()

	b.Publish(Update{Name: "car.rpm", Value: 1}, Update{Name: "pedal.throttle", Value: 0.5})
	batch := <-s.C
	if len(batch) != 1 || batch[0].Name != "car.rpm" {
		t.Fatalf("batch = %+v", batch)
	}

	b.Set("pedal.brake", 1) // no match: nothing delivered
	select {
	case got := <-s.C:
		t.Fatalf("unexpected batch %+v", got)
	default:
	}
}

func TestSlowSubscriberDropsInsteadOfBlocking(t *testing.T) {
	b := New()
	s := b.Subscribe(1)
	defer s.Close()
	for i := range 10 {
		b.Set("x", float64(i))
	}
	if s.Dropped() != 9 {
		t.Fatalf("Dropped = %d, want 9", s.Dropped())
	}
	if u, _ := b.Get("x"); u.Value != 9 {
		t.Fatalf("latest value lost: %v", u)
	}
}

func TestClosedSubscriberGetsNothing(t *testing.T) {
	b := New()
	s := b.Subscribe(1)
	s.Close()
	b.Set("x", 1)
	select {
	case <-s.C:
		t.Fatal("closed sub received a batch")
	default:
	}
}
