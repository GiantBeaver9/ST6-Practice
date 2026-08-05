package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/giantbeaver9/st6-practice/customer-service/internal/model"
)

// fakeStore is an in-test store implementation. It carries the full
// store.Store method set (so it is a drop-in for the real store), but the cache
// only exercises AllConfig; every other method is an unused stub. The tests
// stay independent of any real store backend.
//
// AllConfig returns whatever config/err are currently configured (guarded by
// mu), optionally sleeping for `delay` first so a test can prove that a read
// colliding with a refresh pauses.
type fakeStore struct {
	mu     sync.Mutex
	config []model.CustomerConfig
	err    error
	delay  time.Duration
	calls  int64
}

func (f *fakeStore) setConfig(cfg []model.CustomerConfig, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.config, f.err = cfg, err
}

func (f *fakeStore) AllConfig(ctx context.Context) ([]model.CustomerConfig, error) {
	atomic.AddInt64(&f.calls, 1)
	f.mu.Lock()
	delay, cfg, err := f.delay, f.config, f.err
	f.mu.Unlock()
	if delay > 0 {
		time.Sleep(delay)
	}
	return cfg, err
}

// Unused Store methods — present only to satisfy the interface.
func (f *fakeStore) UpsertCustomer(context.Context, string, string) error { return nil }
func (f *fakeStore) GetCustomer(context.Context, string) (*model.Customer, error) {
	return nil, nil
}
func (f *fakeStore) UpsertEndpoint(context.Context, string, model.Endpoint) error { return nil }
func (f *fakeStore) SetDeliver(context.Context, string, string, bool, string) error {
	return nil
}
func (f *fakeStore) ListEndpoints(context.Context, string) ([]model.Endpoint, error) {
	return nil, nil
}
func (f *fakeStore) Close() {}

// compile-time assertion that the fake satisfies the wrapped Source interface.
// (It also carries the full store.Store method set above, so the same fake is a
// valid store.Store shape once that package's build wiring lands.)
var _ Source = (*fakeStore)(nil)

func sampleConfig() []model.CustomerConfig {
	return []model.CustomerConfig{
		{ID: "acme", Endpoints: []model.Endpoint{
			{EventType: "order.created", Subscribed: true, URL: "https://acme.example/created", Deliver: true},
			{EventType: "order.shipped", Subscribed: true, URL: "https://acme.example/shipped", Deliver: false},
		}},
		{ID: "globex", Endpoints: []model.Endpoint{
			{EventType: "payment.failed", Subscribed: true, URL: "https://globex.example/pf", Deliver: true},
		}},
	}
}

// Positive: New performs an initial Refresh that loads the snapshot at Version 1.
func TestNewLoadsSnapshotAtVersionOne(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)

	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: unexpected error: %v", err)
	}
	snap, ver := c.Snapshot()
	if ver != 1 {
		t.Fatalf("version after New = %d, want 1", ver)
	}
	if len(snap) != 2 {
		t.Fatalf("snapshot len = %d, want 2", len(snap))
	}
}

// Positive: Version increments by one on every successful Refresh.
func TestRefreshIncrementsVersion(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)

	c, err := New(context.Background(), fs) // version 1
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	for want := int64(2); want <= 4; want++ {
		if err := c.Refresh(context.Background()); err != nil {
			t.Fatalf("Refresh: %v", err)
		}
		if got := c.Version(); got != want {
			t.Fatalf("version = %d, want %d", got, want)
		}
	}
}

// Positive: Lookup returns the matching endpoint; misses report found=false.
func TestLookupReturnsEndpoint(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)
	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ep, ok := c.Lookup("acme", "order.created")
	if !ok {
		t.Fatal("Lookup(acme, order.created): found=false, want true")
	}
	if ep.URL != "https://acme.example/created" || !ep.Deliver {
		t.Fatalf("Lookup returned wrong endpoint: %+v", ep)
	}

	if _, ok := c.Lookup("acme", "order.delivered"); ok {
		t.Fatal("Lookup of unconfigured event type: found=true, want false")
	}
	if _, ok := c.Lookup("nobody", "order.created"); ok {
		t.Fatal("Lookup of unknown customer: found=true, want false")
	}
}

// Positive: Snapshot returns a copy — mutating it must not affect cached state.
func TestSnapshotReturnsIndependentCopy(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)
	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	snap, _ := c.Snapshot()
	snap[0].ID = "mutated"
	snap[0].Endpoints[0].URL = "https://evil.example"

	if ep, _ := c.Lookup("acme", "order.created"); ep.URL != "https://acme.example/created" {
		t.Fatalf("mutating a Snapshot leaked into the cache: %+v", ep)
	}
	if _, ok := c.Lookup("mutated", "order.created"); ok {
		t.Fatal("mutating a Snapshot ID leaked into the cache")
	}
}

// Negative: a failing Refresh leaves the prior snapshot and Version unchanged.
func TestFailedRefreshKeepsPriorSnapshot(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)
	c, err := New(context.Background(), fs) // version 1, good snapshot
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	fs.setConfig(nil, errors.New("db down"))
	if err := c.Refresh(context.Background()); err == nil {
		t.Fatal("Refresh with failing store: err=nil, want error")
	}

	snap, ver := c.Snapshot()
	if ver != 1 {
		t.Fatalf("version after failed refresh = %d, want 1 (unchanged)", ver)
	}
	if len(snap) != 2 {
		t.Fatalf("snapshot len after failed refresh = %d, want 2 (unchanged)", len(snap))
	}
	if ep, ok := c.Lookup("acme", "order.created"); !ok || ep.URL != "https://acme.example/created" {
		t.Fatalf("prior snapshot not preserved: %+v ok=%v", ep, ok)
	}
}

// Negative: if the initial Refresh fails, New returns the error and a nil Cache.
func TestNewFailsWhenInitialRefreshFails(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(nil, errors.New("db down"))

	c, err := New(context.Background(), fs)
	if err == nil {
		t.Fatal("New with failing store: err=nil, want error")
	}
	if c != nil {
		t.Fatalf("New with failing store: cache=%v, want nil", c)
	}
}

// Edge: an empty store yields an empty (non-panicking) snapshot at version 1.
func TestEmptyStoreYieldsEmptySnapshot(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig([]model.CustomerConfig{}, nil)

	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	snap, ver := c.Snapshot()
	if ver != 1 {
		t.Fatalf("version = %d, want 1", ver)
	}
	if len(snap) != 0 {
		t.Fatalf("snapshot len = %d, want 0", len(snap))
	}
	if _, ok := c.Lookup("anyone", "order.created"); ok {
		t.Fatal("Lookup against empty snapshot: found=true, want false")
	}
}

// Edge: many concurrent readers running through a refresh must not race or
// deadlock. Run under -race; correctness is "it finishes and version advanced".
func TestConcurrentReadersDuringRefreshNoRace(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)
	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	var wg sync.WaitGroup
	stop := make(chan struct{})

	// Readers hammer Snapshot/Lookup/Version.
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					c.Snapshot()
					c.Lookup("acme", "order.created")
					_ = c.Version()
				}
			}
		}()
	}

	// A few refreshers swap the snapshot concurrently.
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if err := c.Refresh(context.Background()); err != nil {
					t.Errorf("Refresh: %v", err)
					return
				}
			}
		}()
	}

	time.Sleep(20 * time.Millisecond)
	close(stop)
	wg.Wait()

	if got := c.Version(); got < 2 {
		t.Fatalf("version after concurrent refreshes = %d, want >= 2", got)
	}
}

// Edge: a store that blocks briefly during refresh proves reads PAUSE — the
// by-design latency spike (D-001). A reader started while a slow refresh holds
// the write lock cannot return until that refresh releases it, so the reader's
// completion is timestamped at/after the refresh's completion.
func TestReadPausesDuringSlowRefresh(t *testing.T) {
	fs := &fakeStore{}
	fs.setConfig(sampleConfig(), nil)
	c, err := New(context.Background(), fs)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	const block = 60 * time.Millisecond
	fs.mu.Lock()
	fs.delay = block
	fs.mu.Unlock()

	var refreshDone, readDone time.Time
	var wg sync.WaitGroup

	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := c.Refresh(context.Background()); err != nil {
			t.Errorf("Refresh: %v", err)
		}
		refreshDone = time.Now()
	}()

	// Give the refresh time to acquire the write lock before the reader tries.
	time.Sleep(10 * time.Millisecond)

	wg.Add(1)
	go func() {
		defer wg.Done()
		c.Snapshot() // must block until the write lock is released
		readDone = time.Now()
	}()

	wg.Wait()

	if readDone.Before(refreshDone) {
		t.Fatalf("read completed before refresh released the lock: read=%v refresh=%v — reads did not pause",
			readDone, refreshDone)
	}
}
