package queue

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

// run met des demandes en file, dans l'ordre, puis renvoie l'ordre des départs.
func run(t *testing.T, q *Queue, asks []struct {
	name string
	shop int64
	prio Prio
}) []string {
	t.Helper()
	q.Block(60 * time.Millisecond) // Tout le monde attend avant le premier départ.
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	for i, a := range asks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := q.Acquire(context.Background(), a.shop, a.prio, time.Minute)
			if err != nil {
				t.Error(err)
				return
			}
			mu.Lock()
			order = append(order, a.name)
			mu.Unlock()
			release()
		}()
		for n, _ := q.Len(0); n < i+1; n, _ = q.Len(0) {
			time.Sleep(time.Millisecond)
		}
	}
	wg.Wait()
	return order
}

type asks = []struct {
	name string
	shop int64
	prio Prio
}

func TestPriorities(t *testing.T) {
	got := run(t, New(5*time.Millisecond, 1), asks{
		{"recherche", 1, Search}, {"produit", 1, Product}, {"port", 1, Freight},
		{"suivi", 1, Tracking}, {"client", 1, Customer}, {"achat", 1, Purchase},
	})
	if want := []string{"achat", "client", "suivi", "port", "produit", "recherche"}; !reflect.DeepEqual(got, want) {
		t.Error(got)
	}
}

func TestFairShare(t *testing.T) {
	got := run(t, New(5*time.Millisecond, 1), asks{
		{"a1", 1, Product}, {"a2", 1, Product}, {"a3", 1, Product}, {"b1", 2, Product}, {"b2", 2, Product},
	})
	if want := []string{"a1", "b1", "a2", "b2", "a3"}; !reflect.DeepEqual(got, want) {
		t.Error(got)
	}
}

func TestRate(t *testing.T) {
	q := New(40*time.Millisecond, 8)
	start := time.Now()
	for range 4 {
		release, err := q.Acquire(context.Background(), 1, Product, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	if d := time.Since(start); d < 118*time.Millisecond {
		t.Error("trop rapide : ", d)
	}
}

func TestSlowBackground(t *testing.T) {
	q := New(time.Millisecond, 8)
	q.SetSlow(80 * time.Millisecond)
	get := func(p Prio) time.Duration {
		s := time.Now()
		r, err := q.Acquire(context.Background(), 1, p, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		r()
		return time.Since(s)
	}
	get(Product)
	if d := get(Tracking); d > 50*time.Millisecond {
		t.Error("le suivi ne doit pas ralentir : ", d)
	}
	if d := get(Product); d < 40*time.Millisecond {
		t.Error("la tâche de fond doit ralentir : ", d)
	}
}

func TestParallel(t *testing.T) {
	q := New(0, 1)
	release, err := q.Acquire(context.Background(), 1, Product, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Acquire(context.Background(), 1, Purchase, 30*time.Millisecond); !errors.As(err, &Busy{}) {
		t.Error("un seul appel à la fois : ", err)
	}
	release()
	release() // Deux fois : sans effet.
	r, err := q.Acquire(context.Background(), 1, Product, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer r()
	if _, err := q.Acquire(context.Background(), 1, Product, 20*time.Millisecond); err == nil {
		t.Error("la double libération a ouvert une place en trop")
	}
}

func TestBusyAtOnce(t *testing.T) {
	q := New(time.Second, 1)
	q.Block(time.Hour)
	start := time.Now()
	_, err := q.Acquire(context.Background(), 1, Product, 20*time.Second)
	var b Busy
	if !errors.As(err, &b) || b.RetryAfter < 59*time.Minute || time.Since(start) > 200*time.Millisecond {
		t.Error(err, b.RetryAfter)
	}
	if n, _ := q.Len(1); n != 0 {
		t.Error("une demande refusée reste en file")
	}
}

func TestBlock(t *testing.T) {
	q := New(time.Millisecond, 1)
	q.Block(80 * time.Millisecond)
	start := time.Now()
	r, err := q.Acquire(context.Background(), 1, Purchase, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	r()
	if time.Since(start) < 75*time.Millisecond {
		t.Error("parti pendant le blocage")
	}
}

func TestCancel(t *testing.T) {
	q := New(time.Millisecond, 1)
	hold, _ := q.Acquire(context.Background(), 1, Product, time.Second)
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(20*time.Millisecond, cancel)
	if _, err := q.Acquire(ctx, 1, Product, time.Second); !errors.Is(err, context.Canceled) {
		t.Error(err)
	}
	if n, _ := q.Len(1); n != 0 {
		t.Error("la demande annulée reste en file")
	}
	hold()
	r, err := q.Acquire(context.Background(), 1, Product, time.Second)
	if err != nil {
		t.Fatal("place perdue : ", err)
	}
	r()
}

func TestSpacer(t *testing.T) {
	s := &Spacer{Gap: 30 * time.Millisecond}
	start := time.Now()
	for range 4 {
		if err := s.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d < 85*time.Millisecond {
		t.Error(d)
	}
}
