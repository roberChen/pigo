package acp

// Boundary tests for the "how many prompts are ahead of me" bookkeeping that
// makes same-session prompts run in read-loop order (spec §3.5 step 2, §4.2):
// ticketReady decides whether a queued waiter may be dispatched, and
// insertWaiterLocked decides where it sits. Both hinge on a strict comparison,
// so an off-by-one (< vs <=, or a search that stops one slot early or late) would
// silently reorder prompts instead of failing loudly. These tests pin the two
// comparisons directly, without a host, a connection or a goroutine.

import (
	"testing"
)

// TestTicketReadyBoundary pins that only a *strictly smaller* outstanding ticket
// holds a waiter back: earlier arrivals block, later ones never do, and the
// ticket that is being asked about does not block itself.
func TestTicketReadyBoundary(t *testing.T) {
	s := &session{}
	s.announceArrival(1)
	s.announceArrival(2)
	s.announceArrival(3)

	// Nothing earlier than 1 is outstanding, so 1 is ready even though 2 and 3
	// have already been announced.
	if !s.ticketReady(1) {
		t.Fatal("ticketReady(1) = false with only 1,2,3 outstanding; a later arrival must never block an earlier one")
	}
	// 2 and 3 are each held back by a smaller outstanding ticket.
	if s.ticketReady(2) {
		t.Fatal("ticketReady(2) = true while ticket 1 is still decoding")
	}
	if s.ticketReady(3) {
		t.Fatal("ticketReady(3) = true while tickets 1 and 2 are still decoding")
	}
	// A ticket below the whole outstanding set is ready: the check is "is
	// anything smaller outstanding", not "is anything outstanding".
	if !s.ticketReady(0) {
		t.Fatal("ticketReady(0) = false with no ticket smaller than 0")
	}

	// Consuming 1 makes 2 the front runner, and only the ticket that was
	// consumed changes: 3 is still behind 2.
	if got := s.claimArrival(1); got != arrivalDecoding {
		t.Fatalf("claimArrival(1) = %d, want arrivalDecoding", got)
	}
	if !s.ticketReady(2) {
		t.Fatal("ticketReady(2) = false after ticket 1 was claimed")
	}
	if s.ticketReady(3) {
		t.Fatal("ticketReady(3) = true while ticket 2 is still decoding")
	}

	// Claiming 2 frees 3.
	s.claimArrival(2)
	if !s.ticketReady(3) {
		t.Fatal("ticketReady(3) = false after tickets 1 and 2 were claimed")
	}
	s.claimArrival(3)
	// An unknown ticket claims as 0 and is not treated as cancelled (the
	// "never announced" case, which is how a test-driven prompt enters).
	s.claimArrival(2)
	if got := s.claimArrival(999); got != 0 {
		t.Fatalf("claimArrival(999) = %d, want 0 for a never-announced ticket", got)
	}
	if got := s.claimArrival(2); got != 0 {
		t.Fatalf("second claimArrival(2) = %d, want 0 (already consumed)", got)
	}

	// A cancelled arrival is still an outstanding arrival: the prompt it belongs
	// to has not reached the queue yet, and a later ticket must keep waiting so
	// the cancelled prompt is settled in order.
	s.announceArrival(4)
	s.announceArrival(5)
	s.cancelArrivals()
	if s.ticketReady(5) {
		t.Fatal("ticketReady(5) = true while a smaller cancelled ticket is still outstanding")
	}
	if got := s.claimArrival(4); got != arrivalCancelled {
		t.Fatalf("claimArrival(4) = %d, want arrivalCancelled", got)
	}
	if !s.ticketReady(5) {
		t.Fatal("ticketReady(5) = false after the smaller cancelled ticket was claimed")
	}
	if got := s.claimArrival(5); got != arrivalCancelled {
		t.Fatalf("claimArrival(5) = %d, want arrivalCancelled", got)
	}
}

// waiterTickets lists the queue's tickets in order.
func waiterTickets(s *session) []uint64 {
	out := make([]uint64, len(s.promptQueue))
	for i, w := range s.promptQueue {
		out[i] = w.ticket
	}
	return out
}

// TestInsertWaiterLockedBoundary pins the insertion points of the ticket-ordered
// FIFO: empty queue, before the first, between two, after the last, and the
// out-of-order case where a prompt that arrived early finishes decoding late.
func TestInsertWaiterLockedBoundary(t *testing.T) {
	w := func(ticket uint64) *promptWaiter { return &promptWaiter{ticket: ticket} }

	cases := []struct {
		name string
		have []uint64
		add  uint64
		want []uint64
	}{
		{"empty queue", nil, 7, []uint64{7}},
		{"before the first", []uint64{3, 5}, 1, []uint64{1, 3, 5}},
		{"between two", []uint64{1, 5}, 3, []uint64{1, 3, 5}},
		{"after the last", []uint64{1, 3}, 9, []uint64{1, 3, 9}},
		// The late decoder: 2 was announced before 3 and 4 but reaches the queue
		// last. It must still sort first, which is what keeps the read-loop
		// order (spec §3.5 step 2).
		{"late arrival still sorts first", []uint64{3, 4}, 2, []uint64{2, 3, 4}},
		{"only one, larger", []uint64{8}, 2, []uint64{2, 8}},
		{"only one, smaller", []uint64{2}, 8, []uint64{2, 8}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := &session{}
			for _, ticket := range tc.have {
				s.insertWaiterLocked(w(ticket))
			}
			s.insertWaiterLocked(w(tc.add))
			got := waiterTickets(s)
			if len(got) != len(tc.want) {
				t.Fatalf("queue tickets = %v, want %v", got, tc.want)
			}
			for i := range got {
				if got[i] != tc.want[i] {
					t.Fatalf("queue tickets = %v, want %v", got, tc.want)
				}
			}
			// The waiters themselves must move with their tickets, not just the
			// ticket values: the queue is a slice of pointers.
			for i, want := range tc.want {
				if s.promptQueue[i].ticket != want {
					t.Fatalf("queue[%d].ticket = %d, want %d", i, s.promptQueue[i].ticket, want)
				}
			}
		})
	}
}
