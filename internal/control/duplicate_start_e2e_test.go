package control_test

import (
	"context"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/clocktest"
	"github.com/wolffseb/cli-cpms/internal/core"
	"github.com/wolffseb/cli-cpms/internal/ocpptest"
)

// TestStartTransactionAnsweredButNotDelivered is #44, gap 5: the connection
// drops after cpms processed a StartTransaction and before its answer arrived,
// and the station sends the same bytes again once it is back. The duplicate
// must not become a second transaction: it is answered with the first one's
// id, and the first is not ended as superseded (which would have completed its
// Session with a bogus CDR).
func TestStartTransactionAnsweredButNotDelivered(t *testing.T) {
	t.Parallel()

	var p *ocpptest.Proxy
	rclk := clocktest.New(time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC))
	r := newSimRig(t, 5*time.Second, behindProxy(t, &p, rclk))
	r.waitFor(t, "the redial to be scheduled", func() bool { return rclk.Pending() == 0 })

	// The CSMS hears the StartTransaction, and its answer (the only message
	// with a transactionId a station is sent unasked) never arrives.
	p.HoldFrom(`"transactionId"`)
	go func() { _ = r.sim.StartTransaction(context.Background(), 1) }()
	r.waitFor(t, "core to record the transaction", func() bool { return len(r.core.ActiveTransactions("EVSE-1")) == 1 })
	first := r.core.ActiveTransactions("EVSE-1")[0]

	p.Cut()
	r.waitFor(t, "the redial to be scheduled", func() bool { return rclk.Pending() == 1 })
	p.Restore()
	rclk.Advance(time.Second)

	// The station sends the StartTransaction again, and takes the id of the
	// answer in place of its own placeholder (a negative number until then).
	r.waitFor(t, "the replayed StartTransaction to be answered", func() bool { return r.sim.TransactionID(1) > 0 })

	if got := r.sim.TransactionID(1); got != 1 {
		t.Errorf("the station holds transaction %d, want the first one's id, 1", got)
	}
	snap, _ := r.core.Snapshot().ChargePoint(testCP)
	if len(snap.Transactions) != 1 || snap.Transactions[0].ID != first.ID || !snap.Transactions[0].Active() {
		t.Fatalf("transactions = %+v, want only the first one, still running", snap.Transactions)
	}
	if n := len(r.core.Sessions()); n != 1 {
		t.Errorf("%d sessions, want 1", n)
	}
	for _, se := range r.core.Sessions() {
		if se.Status != core.SessionActive {
			t.Errorf("session %s is %s, want it still ACTIVE", se.ID, se.Status)
		}
	}
}
