package client_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
	"github.com/wolffseb/cli-cpms/internal/ocpi/fault"
)

// The fault switch's seam: a call marked with a module is, when that module is
// armed, sent broken (a corrupted copy first, then the real message) or twice.
// What the caller gets back is always the answer to the real message.

const sessionPatch = `{"kwh":2.5,"status":"ACTIVE","last_updated":"2030-01-01T00:00:00.000Z"}`

type faultRig struct {
	t      *testing.T
	rec    *recorder
	url    string
	sw     *fault.Switch
	client *client.Client
	logs   *syncLog
}

type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func newFaultRig(t *testing.T) *faultRig {
	t.Helper()
	rec, srv := newPeer(t)
	logs := &syncLog{}
	sw := fault.New()
	return &faultRig{t: t, rec: rec, url: srv.URL, sw: sw, logs: logs,
		client: client.New(client.Options{Faults: sw, Log: slog.New(slog.NewTextHandler(logs, nil))})}
}

func (r *faultRig) patch(module fault.Module) error {
	r.t.Helper()
	ctx := context.Background()
	if module != "" {
		ctx = fault.WithModule(ctx, module)
	}
	_, err := r.client.Patch(ctx, r.url, json.RawMessage(sessionPatch))
	return err
}

func TestNothingFaultyWhenNothingIsArmed(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	for range 3 {
		if err := r.patch(fault.Sessions); err != nil {
			t.Fatal(err)
		}
	}
	got := r.rec.all()
	if len(got) != 3 {
		t.Fatalf("%d requests for 3 messages", len(got))
	}
	for _, q := range got {
		if q.body != sessionPatch {
			t.Errorf("body %s changed with nothing armed", q.body)
		}
	}
	if strings.Contains(r.logs.String(), "on purpose") {
		t.Errorf("logged a fault with nothing armed:\n%s", r.logs)
	}
}

func TestADuplicateIsTheSameMessageTwice(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	if err := r.sw.Arm(fault.Duplicate, fault.Sessions, 1); err != nil {
		t.Fatal(err)
	}
	if err := r.patch(fault.Sessions); err != nil {
		t.Fatal(err)
	}
	got := r.rec.all()
	if len(got) != 2 || got[0].body != sessionPatch || got[1].body != sessionPatch || got[0].method != http.MethodPatch || got[1].method != http.MethodPatch {
		t.Fatalf("requests = %+v, want the same PATCH twice", got)
	}
	// A request of its own, as a retry is: its id is its own.
	if got[0].header.Get("X-Request-ID") == got[1].header.Get("X-Request-ID") {
		t.Error("the duplicate reuses the X-Request-ID")
	}
	for _, h := range []string{"Authorization", "Content-Type"} {
		if got[0].header.Get(h) != got[1].header.Get(h) {
			t.Errorf("%s differs between the message and its duplicate", h)
		}
	}
	if !strings.Contains(r.logs.String(), "level=WARN") || !strings.Contains(r.logs.String(), "DUPLICATE") {
		t.Errorf("the duplicate was not logged at WARN:\n%s", r.logs)
	}
	// Used up: the next message is single.
	if err := r.patch(fault.Sessions); err != nil {
		t.Fatal(err)
	}
	if n := len(r.rec.all()); n != 3 {
		t.Errorf("%d requests after a third message, want 3", n)
	}
}

func TestABrokenMessageComesBeforeTheRealOne(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	// The peer refuses the broken one, as a strict receiver does. The caller
	// must not see that: the answer it gets is the real message's.
	r.rec.answer = func(w http.ResponseWriter) {
		r.rec.mu.Lock()
		last := r.rec.requests[len(r.rec.requests)-1]
		r.rec.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(last.body, "last_updated") {
			_, _ = io.WriteString(w, `{"status_code":1000,"timestamp":"2030-01-01T00:00:00Z"}`)
			return
		}
		_, _ = io.WriteString(w, `{"status_code":2001,"status_message":"last_updated is missing","timestamp":"2030-01-01T00:00:00Z"}`)
	}
	if err := r.sw.Arm(fault.Broken, fault.Sessions, 2); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := r.patch(fault.Sessions); err != nil {
			t.Fatalf("the caller saw the answer to the broken copy: %v", err)
		}
	}
	got := r.rec.all()
	if len(got) != 4 {
		t.Fatalf("%d requests for 2 messages with 2 broken", len(got))
	}
	for i := 0; i < 4; i += 2 {
		if strings.Contains(got[i].body, "last_updated") || !strings.Contains(got[i].body, `"kwh":2.5`) {
			t.Errorf("request %d = %s, want the broken copy (no last_updated)", i, got[i].body)
		}
		if got[i+1].body != sessionPatch {
			t.Errorf("request %d = %s, want the real message unchanged", i+1, got[i+1].body)
		}
	}
	if !strings.Contains(r.logs.String(), "BROKEN") || !strings.Contains(r.logs.String(), "level=WARN") {
		t.Errorf("the broken message was not logged at WARN:\n%s", r.logs)
	}
	// Used up.
	if err := r.patch(fault.Sessions); err != nil || len(r.rec.all()) != 5 {
		t.Errorf("after the count: err %v, %d requests, want 5", err, len(r.rec.all()))
	}
}

// If the real message fails, the caller sees that, and a retry is the sender's
// business: it consumes the next armed message, or none.
func TestTheCallerSeesTheRealAnswerWhenItFails(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	r.rec.answer = func(w http.ResponseWriter) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, `{"status_code":3000,"status_message":"later","timestamp":"2030-01-01T00:00:00Z"}`)
	}
	_ = r.sw.Arm(fault.Duplicate, fault.Sessions, 1)
	var e *client.Error
	if err := r.patch(fault.Sessions); !errors.As(err, &e) || e.HTTPStatus != http.StatusServiceUnavailable {
		t.Errorf("err = %v, want the 503", err)
	}
	if n := len(r.rec.all()); n != 2 {
		t.Errorf("%d requests, want the message and its duplicate", n)
	}
}

// A fault is for the module it was armed for, and for calls that name a
// module: everything else goes out as it is.
func TestOnlyTheArmedModuleIsFaulty(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	_ = r.sw.Arm(fault.Duplicate, fault.CDRs, 1)
	if err := r.patch(fault.Sessions); err != nil {
		t.Fatal(err)
	}
	if err := r.patch(""); err != nil { // a call that names no module
		t.Fatal(err)
	}
	if _, err := r.client.Get(fault.WithModule(context.Background(), fault.CDRs), r.url); err != nil { // no body: nothing to fault
		t.Fatal(err)
	}
	if n := len(r.rec.all()); n != 3 {
		t.Errorf("%d requests for 3 messages, want no extra", n)
	}
	if st := r.sw.Status(); len(st) != 1 || st[0].Remaining != 1 {
		t.Errorf("the fault for cdrs was used by other messages: %+v", st)
	}
	if _, err := r.client.Post(fault.WithModule(context.Background(), fault.CDRs), r.url, json.RawMessage(`{"id":"1","total_energy":1.5}`)); err != nil {
		t.Fatal(err)
	}
	if n := len(r.rec.all()); n != 5 {
		t.Errorf("%d requests, want the CDR and its duplicate to make 5", n)
	}
}

// A message that cannot be broken is sent as it is, once, with a warning: never
// a half measure.
func TestAMessageThatCannotBeBrokenGoesOutOnce(t *testing.T) {
	t.Parallel()
	r := newFaultRig(t)
	_ = r.sw.Arm(fault.Broken, fault.CDRs, 1)
	if _, err := r.client.Post(fault.WithModule(context.Background(), fault.CDRs), r.url, json.RawMessage(`{"id":"1"}`)); err != nil {
		t.Fatal(err)
	}
	got := r.rec.all()
	if len(got) != 1 || got[0].body != `{"id":"1"}` {
		t.Errorf("requests = %+v", got)
	}
	if !strings.Contains(r.logs.String(), "could not break") {
		t.Errorf("no warning:\n%s", r.logs)
	}
}
