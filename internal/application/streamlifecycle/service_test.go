package streamlifecycle

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	domainasset "zero-web-server/internal/domain/asset"
)

type fakeResolver struct{}

func (fakeResolver) GetResourceByInternalCode(code string) (*domainasset.Resource, error) {
	if code == "" {
		return nil, context.Canceled
	}
	return &domainasset.Resource{ID: "res-" + code}, nil
}

type fakeStopper struct {
	calls atomic.Int32
	last  string
	mu    sync.Mutex
}

func (f *fakeStopper) StopLive(_ context.Context, resourceID string) error {
	f.calls.Add(1)
	f.mu.Lock()
	f.last = resourceID
	f.mu.Unlock()
	return nil
}

func (f *fakeStopper) lastCall() string { f.mu.Lock(); defer f.mu.Unlock(); return f.last }

// 流到达 → LIVE；流离开 → 善后（按资源断流一次）。
func TestArrivalThenDepartureTeardown(t *testing.T) {
	st := &fakeStopper{}
	svc := NewService(fakeResolver{}, st, nil)

	svc.BeginStart("live", "D1_C2")
	if got := svc.Snapshot("live", "D1_C2").State; got != "STARTING" {
		t.Fatalf("want STARTING, got %s", got)
	}
	svc.OnArrival("live", "D1_C2", 12345, 2)
	if got := svc.Snapshot("live", "D1_C2").State; got != "LIVE" {
		t.Fatalf("want LIVE, got %s", got)
	}
	moved := svc.OnDeparture(context.Background(), "live", "D1_C2")
	if !moved {
		t.Fatal("want departure handled")
	}
	if st.calls.Load() != 1 {
		t.Fatalf("want 1 stop call, got %d", st.calls.Load())
	}
	if st.lastCall() != "res-C2" {
		t.Fatalf("want stop res-C2, got %q", st.lastCall())
	}
	if got := svc.Snapshot("live", "D1_C2").State; got != "IDLE" {
		t.Fatalf("want IDLE after teardown, got %s", got)
	}
}

// STARTING 期间的离开事件是旧流迟到注销，跳过善后，不误杀新会话。
func TestDepartureDuringStartingSkipped(t *testing.T) {
	st := &fakeStopper{}
	svc := NewService(fakeResolver{}, st, nil)
	svc.BeginStart("live", "D1_C3")

	if moved := svc.OnDeparture(context.Background(), "live", "D1_C3"); moved {
		t.Fatal("departure during STARTING must be skipped")
	}
	if st.calls.Load() != 0 {
		t.Fatalf("want 0 stop calls, got %d", st.calls.Load())
	}
}

// 显式停止（BeginStop）后，随后的流离开事件不再重复断流。
func TestBeginStopSuppressesDeparture(t *testing.T) {
	st := &fakeStopper{}
	svc := NewService(fakeResolver{}, st, nil)
	svc.BeginStart("live", "D1_C4")
	svc.OnArrival("live", "D1_C4", 1, 0)

	svc.BeginStop("live", "D1_C4") // 显式 stop 已断流
	if moved := svc.OnDeparture(context.Background(), "live", "D1_C4"); moved {
		t.Fatal("departure after BeginStop must be ignored")
	}
	if st.calls.Load() != 0 {
		t.Fatalf("want 0 stop calls, got %d", st.calls.Load())
	}
}

// 无人观看决策：录像/下载不关；否则按 streamOnDemand。
func TestShouldCloseNoneReader(t *testing.T) {
	svc := NewService(fakeResolver{}, &fakeStopper{}, nil)
	svc.BeginStart("live", "D1_C5")
	svc.OnArrival("live", "D1_C5", 1, 0)

	if svc.ShouldCloseNoneReader("live", "D1_C5", true, true) {
		t.Fatal("recording must not close")
	}
	if svc.ShouldCloseNoneReader("live", "D1_C5", false, false) {
		t.Fatal("streamOnDemand=false must not close")
	}
	if !svc.ShouldCloseNoneReader("live", "D1_C5", false, true) {
		t.Fatal("streamOnDemand=true should close")
	}
	if svc.ShouldCloseNoneReader("live", "D1_C5_download", false, true) {
		t.Fatal("download must not close")
	}
	// 无会话的未知流不强关
	if svc.ShouldCloseNoneReader("live", "D9_C9", false, true) {
		t.Fatal("unknown stream must not be forced closed")
	}
}

// Lock 串行化：并发拿锁不互相交叠。
func TestLockSerializes(t *testing.T) {
	svc := NewService(fakeResolver{}, &fakeStopper{}, nil)
	var counter atomic.Int32
	var maxConcurrent atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			unlock := svc.Lock("live", "D1_C6")
			c := counter.Add(1)
			if c > maxConcurrent.Load() {
				maxConcurrent.Store(c)
			}
			time.Sleep(5 * time.Millisecond)
			counter.Add(-1)
			unlock()
		}()
	}
	wg.Wait()
	if maxConcurrent.Load() != 1 {
		t.Fatalf("lock must serialize, max concurrent=%d", maxConcurrent.Load())
	}
}
