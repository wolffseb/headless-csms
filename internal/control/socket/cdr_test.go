package socket_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/control/socket"
	"github.com/wolffseb/cli-cpms/internal/ocpi/cdrs"
)

// The CDR operations: an empty list, and the codes a script sees for a CDR
// that does not exist (usage) or no id at all.
func TestCDROperations(t *testing.T) {
	t.Parallel()
	path := serveWith(t, context.Background(), fakeStation{}, func(*socket.Options) {})

	raw, err := call(t, path, socket.Request{Op: socket.OpCDRList})
	if err != nil {
		t.Fatal(err)
	}
	var list socket.CDRListResult
	if err := json.Unmarshal(raw, &list); err != nil || list.CDRs == nil || len(list.CDRs) != 0 {
		t.Errorf("empty list = %s (%v), want {\"cdrs\":[]}", raw, err)
	}
	for _, op := range []socket.Op{socket.OpCDRResend, socket.OpCDRCredit} {
		for _, id := range []string{"", "nope"} {
			_, err := call(t, path, socket.Request{Op: op, CDRID: id})
			var se *socket.Error
			if !errors.As(err, &se) || se.Code != socket.CodeUsage {
				t.Errorf("%s %q: err = %v, want a usage error", op, id, err)
			}
		}
	}
}

// Status mentions the CDR sender only once it has something to say.
func TestBuildCDRStatus(t *testing.T) {
	t.Parallel()
	if got := socket.BuildCDRStatus(cdrs.Status{}); got != nil {
		t.Errorf("nothing to report gave %+v", got)
	}
	if got := socket.BuildCDRStatus(cdrs.Status{Pending: 2, Rejected: 1}); got == nil || got.Pending != 2 || got.Rejected != 1 {
		t.Errorf("status = %+v", got)
	}
}
