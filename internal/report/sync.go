package report

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/Brady3035/silo-plugin-playback-reporting/internal/silo"
)

// Sync timing. A play is written when it stops, and can be written again
// (another replica finalizing its copy), so incremental reads overlap the
// newest play held by incrementalOverlap. A full read now and then drops
// plays Silo deleted (an account removed) and picks up renamed titles.
const (
	incrementalEvery   = 2 * time.Minute
	fullEvery          = 6 * time.Hour
	incrementalOverlap = 30 * time.Minute
	retryAfterError    = 1 * time.Minute
	// maxPages bounds one read so a broken cursor cannot loop forever:
	// 200 plays a page is 10 million plays.
	maxPages = 50000
)

// History paging stays well below Silo's default per-key limit (20 requests a
// second, burst 20), which the sync shares with live-session polling, format
// backfill and startup checks. Page 1 runs immediately; later pages wait
// syncPageEvery. A 429 waits for Silo's Retry-After (syncRetryAfter when it
// sends none, capped at a minute) and retries the same page up to
// syncMaxRateLimited times before failing the sync. Vars for tests.
var (
	syncPageEvery  = 100 * time.Millisecond
	syncRetryAfter = 2 * time.Second
)

const syncMaxRateLimited = 10

// HistoryReader is the part of silo.Client the syncer uses.
type HistoryReader interface {
	HistoryPage(ctx context.Context, endedAfter time.Time, cursor string) ([]silo.HistoryEntry, string, error)
}

// Status is what the page shows about the last sync.
type Status struct {
	Ready      bool      `json:"ready"` // a full read has completed
	Syncing    bool      `json:"syncing"`
	LastSync   time.Time `json:"last_sync,omitzero"`
	LastError  string    `json:"last_error,omitempty"`
	Plays      int       `json:"plays"`
	Configured bool      `json:"configured"`
}

// Syncer keeps a Store in step with Silo's playback history.
type Syncer struct {
	reader HistoryReader
	store  *Store
	logger *slog.Logger
	now    func() time.Time

	mu        sync.Mutex
	status    Status
	lastFull  time.Time
	kick      chan struct{}
	firstDone chan struct{}
}

// NewSyncer returns a syncer; Run starts it.
func NewSyncer(reader HistoryReader, store *Store, logger *slog.Logger) *Syncer {
	return &Syncer{reader: reader, store: store, logger: logger, now: time.Now,
		kick: make(chan struct{}, 1), firstDone: make(chan struct{}), status: Status{Configured: reader != nil}}
}

// WaitReady waits up to maxWait for the first full sync to finish (or report
// an error), so a page opened right after startup does not render empty.
func (s *Syncer) WaitReady(ctx context.Context, maxWait time.Duration) {
	if s == nil || maxWait <= 0 {
		return
	}
	s.mu.Lock()
	if !s.status.Configured || s.status.Ready || s.status.LastError != "" || s.firstDone == nil {
		s.mu.Unlock()
		return
	}
	ch := s.firstDone
	s.mu.Unlock()

	timer := time.NewTimer(maxWait)
	defer timer.Stop()
	select {
	case <-ch:
	case <-ctx.Done():
	case <-timer.C:
	}
}

// Status reports the last sync.
func (s *Syncer) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.status
	st.Plays = s.store.Len()
	return st
}

// Kick asks for an incremental read soon, for example when the page opens.
func (s *Syncer) Kick() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// Run syncs until ctx ends.
func (s *Syncer) Run(ctx context.Context) {
	if s.reader == nil {
		return
	}
	for {
		wait := incrementalEvery
		if err := s.syncOnce(ctx); err != nil {
			wait = retryAfterError
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-s.kick:
			timer.Stop()
		}
	}
}

func (s *Syncer) syncOnce(ctx context.Context) error {
	s.mu.Lock()
	full := !s.status.Ready || s.now().Sub(s.lastFull) >= fullEvery
	s.status.Syncing = true
	s.mu.Unlock()

	var since time.Time
	if !full {
		if latest := s.store.Latest(); !latest.IsZero() {
			since = latest.Add(-incrementalOverlap)
		}
	}
	plays, err := s.read(ctx, since)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Syncing = false
	if err != nil {
		s.status.LastError = silo.Explain(err)
		if s.firstDone != nil {
			close(s.firstDone)
			s.firstDone = nil
		}
		if ctx.Err() == nil {
			s.logger.Warn("playback history sync failed", "full", full, "error", err)
		}
		return err
	}
	if full {
		s.store.Replace(plays)
		s.lastFull = s.now()
		s.status.Ready = true
		if s.firstDone != nil {
			close(s.firstDone)
			s.firstDone = nil
		}
	} else {
		s.store.Upsert(plays)
	}
	s.status.LastSync = s.now()
	s.status.LastError = ""
	return nil
}

func (s *Syncer) read(ctx context.Context, since time.Time) ([]Play, error) {
	var plays []Play
	cursor := ""
	for page := range maxPages {
		if page > 0 {
			if err := sleepCtx(ctx, syncPageEvery); err != nil {
				return nil, err
			}
		}
		var (
			entries []silo.HistoryEntry
			next    string
			err     error
		)
		for limited := 0; ; limited++ {
			entries, next, err = s.reader.HistoryPage(ctx, since, cursor)
			var status *silo.StatusError
			if !errors.As(err, &status) || status.Status != http.StatusTooManyRequests || limited >= syncMaxRateLimited {
				break
			}
			wait := status.RetryAfter
			if wait <= 0 {
				wait = syncRetryAfter
			}
			if err := sleepCtx(ctx, min(wait, time.Minute)); err != nil {
				return nil, err
			}
		}
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			plays = append(plays, PlayFrom(e))
		}
		if next == "" || next == cursor {
			return plays, nil
		}
		cursor = next
	}
	return plays, nil
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
