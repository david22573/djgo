package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"
)

func fakeCtl(string, []string, time.Duration) string { return "ok" }

type recordedCtlCall struct {
	cmd  string
	args []string
}

type recordingCtl struct {
	mu    sync.Mutex
	calls []recordedCtlCall
}

func (r *recordingCtl) call(cmd string, args []string, timeout time.Duration) string {
	r.mu.Lock()
	r.calls = append(r.calls, recordedCtlCall{cmd: cmd, args: slices.Clone(args)})
	r.mu.Unlock()
	return fakeCtl(cmd, args, timeout)
}

func (r *recordingCtl) wantCalls(t *testing.T, want ...recordedCtlCall) {
	t.Helper()
	r.mu.Lock()
	defer r.mu.Unlock()
	if !reflect.DeepEqual(r.calls, want) {
		t.Errorf("controller calls = %+v, want %+v", r.calls, want)
	}
}

func recordBotCtl(t *testing.T) *recordingCtl {
	t.Helper()
	rec := &recordingCtl{}
	oldCtl := botCtl
	botCtl = rec.call
	t.Cleanup(func() { botCtl = oldCtl })
	return rec
}

type fakeMPV map[string]any

var _ mpvView = fakeMPV(nil)

func fakeMPVProp[T any](ctx context.Context, props fakeMPV, name string) (T, error) {
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	value := props[name]
	if err, ok := value.(error); ok {
		return zero, err
	}
	if prop, ok := value.(T); ok {
		return prop, nil
	}
	return zero, fmt.Errorf("mpv property %q: want %T, got %T", name, zero, value)
}

func (m fakeMPV) PropInt(ctx context.Context, name string) (int, error) {
	return fakeMPVProp[int](ctx, m, name)
}

func (m fakeMPV) PropString(ctx context.Context, name string) (string, error) {
	return fakeMPVProp[string](ctx, m, name)
}

func (m fakeMPV) PropFloat(ctx context.Context, name string) (float64, error) {
	return fakeMPVProp[float64](ctx, m, name)
}

func (m fakeMPV) PropBool(ctx context.Context, name string) (bool, error) {
	return fakeMPVProp[bool](ctx, m, name)
}

// serveFakeCtl answers callbacks over the real control protocol on a scratch socket.
// Ping is a readiness probe and does not count as a routed command.
func serveFakeCtl(t *testing.T) *recordingCtl {
	t.Helper()
	liveGuard(t)
	ln, err := net.Listen("unix", ctlSock())
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingCtl{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			func() {
				defer conn.Close()
				_ = conn.SetDeadline(time.Now().Add(2 * time.Second))
				var req ctlRequest
				if err := json.NewDecoder(conn).Decode(&req); err != nil {
					t.Errorf("decode control request: %v", err)
					return
				}
				out := "pong"
				if req.Cmd != "ping" {
					out = rec.call(req.Cmd, req.Args, 0)
				}
				if err := json.NewEncoder(conn).Encode(ctlReply{ID: req.ID, Out: out}); err != nil {
					t.Errorf("encode control reply: %v", err)
				}
			}()
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-done
	})
	return rec
}

func TestTitleCacheLookupTitle(t *testing.T) {
	const url = "https://www.youtube.com/watch?v=UE_-obgiWm0"
	const title = "Fixture title"
	path := filepath.Join(t.TempDir(), "titles.json")
	cache := newTitleCache(path)
	calls := 0
	cache.resolveFn = func(got string) string {
		if got != url {
			t.Errorf("resolver URL = %q, want %q", got, url)
		}
		calls++
		return title
	}

	if got := cache.lookupTitle(url); got != title || calls != 1 {
		t.Fatalf("lookupTitle = %q with %d resolver calls, want %q with 1 call", got, calls, title)
	}
	if got := cache.resolve(url); got != title || calls != 2 {
		t.Fatalf("resolve = %q with %d resolver calls, want %q with 2 calls", got, calls, title)
	}
	if got := cache.resolve(url); got != title || calls != 2 {
		t.Errorf("cached resolve = %q with %d resolver calls, want %q with 2 calls", got, calls, title)
	}
	if got := newTitleCache(path).get(url); got != title {
		t.Errorf("persisted title = %q, want %q", got, title)
	}
}
