package report

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/Brady3035/silo-plugin-playback-reporting/internal/silo"
)

// watchingHistory is fakeHistory that records, before answering each page,
// how many plays the store held and when the request started.
type watchingHistory struct {
	fakeHistory
	store  *Store
	held   []int
	gens   []uint64
	starts []time.Time
	delay  time.Duration
}

func (w *watchingHistory) HistoryPage(ctx context.Context, endedAfter time.Time, cursor string) ([]silo.HistoryEntry, string, error) {
	w.starts = append(w.starts, time.Now())
	w.held = append(w.held, w.store.Len())
	w.gens = append(w.gens, w.store.Generation())
	if w.delay > 0 {
		time.Sleep(w.delay)
	}
	return w.fakeHistory.HistoryPage(ctx, endedAfter, cursor)
}

func TestFirstReadFillsTheStoreAsPagesArrive(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	store := NewStore()
	w := &watchingHistory{store: store}
	for i := range 5 {
		w.entries = append([]silo.HistoryEntry{entry(fmt.Sprint(i), base.Add(time.Duration(i)*time.Hour), 60, ptr(60.0))}, w.entries...)
	}
	s := NewSyncer(w, store, quiet)
	now := base.Add(10 * time.Hour)
	s.now = func() time.Time { return now }

	if err := s.syncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	// Pages of two: the store held 0, then 2, then 4 plays as each page was asked for.
	if fmt.Sprint(w.held) != "[0 2 4]" || store.Len() != 5 || !s.Status().Ready {
		t.Fatalf("first read: store held %v before each page, %d after, ready %v", w.held, store.Len(), s.Status().Ready)
	}

	// A later full read keeps serving the previous history until it finishes,
	// then drops the play Silo no longer has.
	w.entries = w.entries[:4]
	w.held, w.gens = nil, nil
	now = now.Add(fullEvery)
	if err := s.syncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i, g := range w.gens {
		if g != w.gens[0] || w.held[i] != 5 {
			t.Fatalf("full resync changed the store mid-read: held %v, generations %v", w.held, w.gens)
		}
	}
	if store.Len() != 4 {
		t.Fatalf("full resync kept %d plays, want 4", store.Len())
	}
}

func TestSyncPacesPagesFromTheirStart(t *testing.T) {
	defer func(old time.Duration) { syncPageEvery = old }(syncPageEvery)
	syncPageEvery = 30 * time.Millisecond

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	store := NewStore()
	w := &watchingHistory{store: store, delay: 20 * time.Millisecond}
	for i := range 6 {
		w.entries = append(w.entries, entry(fmt.Sprint(i), base.Add(-time.Duration(i)*time.Hour), 60, ptr(60.0)))
	}
	s := NewSyncer(w, store, quiet)
	if err := s.syncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(w.starts) != 3 {
		t.Fatalf("%d page requests, want 3", len(w.starts))
	}
	for i := 1; i < len(w.starts); i++ {
		if gap := w.starts[i].Sub(w.starts[i-1]); gap < syncPageEvery {
			t.Fatalf("page %d started %v after the previous one, want at least %v", i, gap, syncPageEvery)
		}
	}
	// A page slower than the pace doesn't wait again afterwards.
	w.delay, w.starts = 50*time.Millisecond, nil
	s.mu.Lock()
	s.status.Ready = false
	s.mu.Unlock()
	if err := s.syncOnce(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := 1; i < len(w.starts); i++ {
		if gap := w.starts[i].Sub(w.starts[i-1]); gap > 50*time.Millisecond+syncPageEvery/2 {
			t.Fatalf("page %d waited %v after a slow page", i, gap)
		}
	}
}

func TestStatusRouteReportsSyncProgress(t *testing.T) {
	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	store := NewStore()
	store.Upsert([]Play{PlayFrom(entry("a", base, 60, ptr(60.0)))})
	s := NewSyncer(&fakeHistory{}, store, quiet)
	h := &Handler{Store: store}
	h.Configure(s, nil, "")

	if resp, _ := h.Handle(t.Context(), request("/status", "user", nil)); resp.GetStatusCode() != 403 {
		t.Fatalf("status as a user: %d", resp.GetStatusCode())
	}
	resp, _ := h.Handle(t.Context(), request("/status", "admin", nil))
	var st Status
	if err := json.Unmarshal(resp.GetBody(), &st); err != nil || resp.GetStatusCode() != 200 {
		t.Fatalf("status: %d %s", resp.GetStatusCode(), resp.GetBody())
	}
	if !st.Configured || st.Ready || st.Plays != 1 {
		t.Fatalf("status before the first read: %+v", st)
	}

	h.Configure(nil, nil, "Add an API key.")
	if resp, _ := h.Handle(t.Context(), request("/status", "admin", nil)); resp.GetStatusCode() != 503 {
		t.Fatalf("unconfigured status: %d", resp.GetStatusCode())
	}
}
