package state

import "sync"

// EditQueue orders callers waiting for exclusive access to the family's state.
// One caller at a time leads: it runs its own edit and then up to a batch of
// those queued behind it, so the state passes from edit to edit without waking
// a caller for each.
type EditQueue[T any] struct {
	mu      sync.Mutex
	led     bool
	waiting []queuedEdit[T]
}

type queuedEdit[T any] struct {
	item T
	turn chan bool
}

// Join makes the caller the lead when nobody leads (returning lead=true,
// turn=nil), and otherwise queues item behind edits already waiting and
// returns a channel that receives true once another caller ran it, or false
// when this caller is to lead next.
func (q *EditQueue[T]) Join(item T) (lead bool, turn <-chan bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if !q.led {
		q.led = true
		return true, nil
	}
	ch := make(chan bool, 1)
	q.waiting = append(q.waiting, queuedEdit[T]{item: item, turn: ch})
	return false, ch
}

// TakenEdit pairs a queued item with its completion notification channel.
type TakenEdit[T any] struct {
	Item T
	done chan bool
}

// Complete wakes the waiting caller after the lead has finished running Item.
func (e TakenEdit[T]) Complete() {
	e.done <- true
}

// Take removes up to n of the edits that have waited longest, for the lead.
func (q *EditQueue[T]) Take(n int) []TakenEdit[T] {
	q.mu.Lock()
	defer q.mu.Unlock()
	n = min(n, len(q.waiting))
	if n == 0 {
		return nil
	}
	taken := make([]TakenEdit[T], n)
	for i := range n {
		taken[i] = TakenEdit[T]{Item: q.waiting[i].item, done: q.waiting[i].turn}
	}
	clear(q.waiting[:n])
	if q.waiting = q.waiting[n:]; len(q.waiting) == 0 {
		q.waiting = nil
	}
	return taken
}

// Pass ends a caller's lead: the caller whose edit has waited longest leads
// next, and nobody does when none waits.
func (q *EditQueue[T]) Pass() {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.waiting) == 0 {
		q.led = false
		return
	}
	heir := q.waiting[0]
	q.waiting[0] = queuedEdit[T]{}
	if q.waiting = q.waiting[1:]; len(q.waiting) == 0 {
		q.waiting = nil
	}
	heir.turn <- false
}

// Status reports whether a lead is active and how many edits are waiting.
func (q *EditQueue[T]) Status() (led bool, waiting int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.led, len(q.waiting)
}
