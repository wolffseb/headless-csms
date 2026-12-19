package client_test

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/wolffseb/cli-cpms/internal/ocpi/client"
)

// The answer's headers reach the caller, on success and on failure: the CDRs
// module's POST answers with the new object's URL in Location
// (mod_cdrs.asciidoc, Response Headers).
func TestResponseHeadersReachTheCaller(t *testing.T) {
	t.Parallel()
	rec, srv := newPeer(t)
	c := client.New(client.Options{})

	rec.answer = func(w http.ResponseWriter) {
		w.Header().Set("Location", "https://emsp.example/cdrs/1")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status_code":1000,"timestamp":"2026-10-22T10:00:00Z"}`))
	}
	resp, err := c.Post(context.Background(), srv.URL, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.HTTPStatus != http.StatusCreated || resp.Header.Get("Location") != "https://emsp.example/cdrs/1" {
		t.Errorf("response = %d %v", resp.HTTPStatus, resp.Header)
	}

	rec.answer = func(w http.ResponseWriter) {
		w.Header().Set("Location", "https://emsp.example/cdrs/2")
		_, _ = w.Write([]byte(`{"status_code":2001,"status_message":"no","timestamp":"2026-10-22T10:00:00Z"}`))
	}
	_, err = c.Post(context.Background(), srv.URL, map[string]string{})
	var e *client.Error
	if !errors.As(err, &e) || e.StatusCode != 2001 || e.Header.Get("Location") == "" {
		t.Errorf("error = %#v", err)
	}
}

// BackoffUpTo doubles from a second to the caller's cap, which can be above
// the default's thirty seconds.
func TestBackoffUpToHonoursItsCap(t *testing.T) {
	t.Parallel()
	for retry := 1; retry <= 20; retry++ {
		for range 50 {
			if d := client.BackoffUpTo(retry, 5*time.Minute); d > 5*time.Minute || d < time.Second {
				t.Fatalf("retry %d: %v", retry, d)
			}
		}
	}
	if d := client.BackoffUpTo(20, 5*time.Minute); d != 5*time.Minute {
		t.Errorf("late retry waits %v, want the cap", d)
	}
	if d := client.BackoffUpTo(20, 2*time.Second); d > 2*time.Second {
		t.Errorf("a cap of 2s gave %v", d)
	}
}
