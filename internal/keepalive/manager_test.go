package keepalive

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

type mockPinger struct {
	calls atomic.Int32
	err   error
}

func (m *mockPinger) KeepAlive(_ context.Context, _ string) error {
	m.calls.Add(1)
	return m.err
}

func TestKeepAliveStartAndStop(t *testing.T) {
	p := &mockPinger{}
	mgr := NewManager(p, Callbacks{})
	defer mgr.StopAll()

	mgr.Start("m-s-test", 30)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap := mgr.Snapshot()
		if st, ok := snap["m-s-test"]; ok && st.SuccessCount >= 1 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	snap := mgr.Snapshot()
	st, ok := snap["m-s-test"]
	if !ok || st.SuccessCount < 1 || st.LastResult != "ok" {
		t.Fatalf("expected successful initial keep-alive ping, got %+v", snap)
	}

	mgr.Stop("m-s-test")
	if _, exists := mgr.Snapshot()["m-s-test"]; exists {
		t.Fatalf("expected endpoint removed after Stop")
	}
}

func TestKeepAliveAutoStopOn404(t *testing.T) {
	p := &mockPinger{err: errors.New("目标机器不存在或已被回收（HTTP 404）")}
	mgr := NewManager(p, Callbacks{})
	defer mgr.StopAll()

	mgr.Start("m-s-gone", 30)

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if p.calls.Load() >= 1 {
			if _, exists := mgr.Snapshot()["m-s-gone"]; !exists {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("expected 404 to auto-stop worker, snapshot=%+v", mgr.Snapshot())
}
