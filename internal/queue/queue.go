// Package queue donne les places d'appel vers un fournisseur : un rythme, des priorités
// et un partage équitable entre boutiques.
package queue

import (
	"context"
	"sync"
	"time"
)

// Prio : plus le nombre est petit, plus l'appel est urgent.
type Prio int

// Priorités, de la plus urgente à la moins urgente.
const (
	Purchase Prio = iota
	Customer
	Tracking
	Freight
	Product
	Search
)

// Busy : l'attente dépasserait la limite demandée.
type Busy struct{ RetryAfter time.Duration }

func (Busy) Error() string { return "file d'attente pleine" }

type waiter struct {
	shop  int64
	prio  Prio
	seq   uint64
	ready chan struct{}
}

// Queue est la file d'un compte ou d'une application.
type Queue struct {
	mu       sync.Mutex
	interval time.Duration
	slow     time.Duration // écart imposé aux tâches de fond (0 : aucun)
	max      int
	running  int
	last     time.Time
	lastSlow time.Time
	blocked  time.Time
	waiting  []*waiter
	served   map[int64]uint64
	seq      uint64
	timer    *time.Timer
}

// New crée une file : un départ par « interval », « parallel » appels en cours au plus.
func New(interval time.Duration, parallel int) *Queue {
	return &Queue{interval: interval, max: parallel, served: map[int64]uint64{}}
}

// SetInterval change le rythme.
func (q *Queue) SetInterval(d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.interval = d
	q.dispatch()
}

// SetSlow espace les tâches de fond (port, produit, recherche).
func (q *Queue) SetSlow(d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.slow = d
	q.dispatch()
}

// Block suspend tous les départs pendant d (blocage annoncé par le fournisseur).
func (q *Queue) Block(d time.Duration) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if t := time.Now().Add(d); t.After(q.blocked) {
		q.blocked = t
	}
	q.dispatch()
}

// Len est le nombre d'appels en attente, en tout et pour une boutique.
func (q *Queue) Len(shop int64) (all, own int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, w := range q.waiting {
		if w.shop == shop {
			own++
		}
	}
	return len(q.waiting), own
}

// Acquire attend une place. release doit être appelé à la fin de l'appel.
func (q *Queue) Acquire(ctx context.Context, shop int64, prio Prio, maxWait time.Duration) (release func(), err error) {
	q.mu.Lock()
	if est := q.estimate(shop, prio); est > maxWait {
		q.mu.Unlock()
		return nil, Busy{RetryAfter: est - maxWait + time.Second}
	}
	q.seq++
	w := &waiter{shop: shop, prio: prio, seq: q.seq, ready: make(chan struct{})}
	q.waiting = append(q.waiting, w)
	q.dispatch()
	q.mu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-w.ready:
		return q.releaser(), nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = Busy{RetryAfter: maxWait}
	}
	q.mu.Lock()
	for i, x := range q.waiting {
		if x == w {
			q.waiting = append(q.waiting[:i], q.waiting[i+1:]...)
			q.mu.Unlock()
			return nil, err
		}
	}
	q.mu.Unlock()
	return q.releaser(), nil // La place est arrivée au même instant.
}

func (q *Queue) releaser() func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			q.mu.Lock()
			q.running--
			q.dispatch()
			q.mu.Unlock()
		})
	}
}

// estimate évalue l'attente d'une nouvelle demande, partage équitable compris.
func (q *Queue) estimate(shop int64, prio Prio) time.Duration {
	ahead, own := 0, 0
	per := map[int64]int{}
	for _, w := range q.waiting {
		switch {
		case w.prio < prio:
			ahead++
		case w.prio == prio && w.shop == shop:
			own++
		case w.prio == prio:
			per[w.shop]++
		}
	}
	for _, n := range per {
		ahead += min(n, own+1)
	}
	ahead += own
	now := time.Now()
	start := q.next(now, prio)
	step := q.interval
	if prio >= Freight && q.slow > step {
		step = q.slow
	}
	return start.Sub(now) + time.Duration(ahead)*step
}

func (q *Queue) next(now time.Time, prio Prio) time.Time {
	t := q.last.Add(q.interval)
	if q.blocked.After(t) {
		t = q.blocked
	}
	if prio >= Freight && q.slow > 0 {
		if s := q.lastSlow.Add(q.slow); s.After(t) {
			t = s
		}
	}
	if t.Before(now) {
		t = now
	}
	return t
}

// dispatch donne les places libres. Appelé avec le verrou.
func (q *Queue) dispatch() {
	for len(q.waiting) > 0 && q.running < q.max {
		now := time.Now()
		best, wake := -1, time.Time{}
		for i, w := range q.waiting {
			if t := q.next(now, w.prio); t.After(now) {
				if wake.IsZero() || t.Before(wake) {
					wake = t
				}
				continue
			}
			if best < 0 || q.before(w, q.waiting[best]) {
				best = i
			}
		}
		if best < 0 {
			if q.timer != nil {
				q.timer.Stop()
			}
			q.timer = time.AfterFunc(wake.Sub(now), func() {
				q.mu.Lock()
				q.dispatch()
				q.mu.Unlock()
			})
			return
		}
		w := q.waiting[best]
		q.waiting = append(q.waiting[:best], q.waiting[best+1:]...)
		q.running++
		q.last = now
		if w.prio >= Freight {
			q.lastSlow = now
		}
		q.seq++
		q.served[w.shop] = q.seq
		close(w.ready)
	}
}

// before : la priorité d'abord, puis la boutique servie il y a le plus longtemps, puis l'ordre d'arrivée.
func (q *Queue) before(a, b *waiter) bool {
	if a.prio != b.prio {
		return a.prio < b.prio
	}
	if a.shop != b.shop && q.served[a.shop] != q.served[b.shop] {
		return q.served[a.shop] < q.served[b.shop]
	}
	return a.seq < b.seq
}

// Spacer impose un écart minimal entre tous les départs (limite par adresse IP de CJ).
type Spacer struct {
	mu   sync.Mutex
	Gap  time.Duration
	next time.Time
}

// Wait attend son tour.
func (s *Spacer) Wait(ctx context.Context) error {
	s.mu.Lock()
	now := time.Now()
	if s.next.Before(now) {
		s.next = now
	}
	at := s.next
	s.next = at.Add(s.Gap)
	s.mu.Unlock()
	t := time.NewTimer(time.Until(at))
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
