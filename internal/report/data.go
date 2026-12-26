package report

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"sync"
	"time"
)

// The page loads every play once, in chunks, and computes all reports in the
// browser. The host proxy authorizes plugin requests with a launch cookie that
// lasts five minutes and is not renewed, so a page that kept asking the plugin
// for each report would stop working five minutes after it opened.
//
// Chunks are gzipped JSON (Silo doesn't compress plugin responses; the page
// unzips them with DecompressionStream), about a fifth of the raw size. The
// host reads at most 4 MiB per plugin response, so a chunk that compresses
// to more than maxChunkBytes is split again with fewer plays.
const (
	playsPerChunk = 100000
	minPerChunk   = 5000
	snapshotTTL   = 10 * time.Minute
	keptSnapshots = 4
)

// Row columns, in order, as the page reads them (app.js mirrors this list).
var rowColumns = []string{
	"ended", "started", "user", "profile", "title", "series", "season", "episode",
	"type", "method", "watched", "duration", "flags", "client", "location", "live_method", "format",
}

// Row flags.
const (
	flagCompleted = 1 << iota
	flagEstimated
)

// playRow is one compact row in a /data chunk, matching rowColumns in order.
// Using a fixed array with custom JSON marshaling avoids millions of []any
// slice and interface boxing allocations on large histories.
type playRow [17]int64

func (r playRow) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 96)
	b = append(b, '[')
	for i, v := range r {
		if i > 0 {
			b = append(b, ',')
		}
		b = strconv.AppendInt(b, v, 10)
	}
	b = append(b, ']')
	return b, nil
}

// chunk is one /data response.
type chunk struct {
	Snapshot string `json:"snapshot"`
	// Seq is the store's highest play number when the data was read: the
	// page passes it as since= to get only plays read after it.
	Seq         uint64    `json:"seq"`
	Index       int       `json:"chunk"`
	Count       int       `json:"chunks"`
	GeneratedAt time.Time `json:"generated_at"`
	Status      Status    `json:"status"`
	Features    features  `json:"features"`
	Columns     []string  `json:"columns"`
	Dict        dict      `json:"dict"`
	Plays       []playRow `json:"plays"`
}

type features struct {
	Clients         bool   `json:"clients"`
	ClientsError    string `json:"clients_error,omitempty"`
	BackfillRunning bool   `json:"backfill_running,omitempty"`
	MissingFormats  bool   `json:"missing_formats,omitempty"`
	// Report settings, so the page can say what it leaves out.
	MinSeconds  int `json:"min_seconds"`
	IgnoreRules int `json:"ignore_rules"`
	Hidden      int `json:"hidden"`
}

// dict holds each chunk's repeated strings once; rows refer to them by index.
type dict struct {
	Users     [][2]string  `json:"users"` // [id, name]
	Profiles  []string     `json:"profiles"`
	Titles    [][2]string  `json:"titles"` // [item id, title]
	Series    []string     `json:"series"`
	Types     []string     `json:"types"`
	Methods   []string     `json:"methods"`
	Clients   []string     `json:"clients"`
	Locations []string     `json:"locations"`
	Formats   []FileFormat `json:"formats"`
}

type interner struct {
	index map[string]int
}

func (in *interner) add(list *[]string, value string) int {
	if i, ok := in.index[value]; ok {
		return i
	}
	in.index[value] = len(*list)
	*list = append(*list, value)
	return in.index[value]
}

// maxChunkBytes is the largest compressed chunk sent (a var for tests).
var maxChunkBytes = 3 << 20

// encodeChunks splits plays into gzipped /data responses. clients may be nil.
func encodeChunks(id string, seq uint64, plays []Play, status Status, feat features, clients *Tracker, now time.Time) ([][]byte, error) {
	for per := playsPerChunk; ; per /= 2 {
		out, err := encodeChunksOf(per, id, seq, plays, status, feat, clients, now)
		if err != nil {
			return nil, err
		}
		fits := true
		for _, b := range out {
			fits = fits && len(b) <= maxChunkBytes
		}
		if fits || per/2 < minPerChunk {
			return out, nil
		}
	}
}

func encodeChunksOf(playsPerChunk int, id string, seq uint64, plays []Play, status Status, feat features, clients *Tracker, now time.Time) ([][]byte, error) {
	n := max(1, int(math.Ceil(float64(len(plays))/float64(playsPerChunk))))
	out := make([][]byte, 0, n)
	for i := range n {
		part := plays[min(i*playsPerChunk, len(plays)):min((i+1)*playsPerChunk, len(plays))]
		c := chunk{Snapshot: id, Seq: seq, Index: i, Count: n, GeneratedAt: now, Status: status, Features: feat,
			Columns: rowColumns, Plays: make([]playRow, 0, len(part))}
		users := map[string]int{}
		titles := map[[2]string]int{}
		profiles := &interner{map[string]int{}}
		series := &interner{map[string]int{}}
		types := &interner{map[string]int{}}
		methods := &interner{map[string]int{}}
		clientNames := &interner{map[string]int{}}
		locations := &interner{map[string]int{}}
		formats := map[FileFormat]int{}
		for _, p := range part {
			u, ok := users[p.UserID]
			if !ok {
				u = len(c.Dict.Users)
				users[p.UserID] = u
				c.Dict.Users = append(c.Dict.Users, [2]string{p.UserID, p.User})
			}
			tkey := [2]string{p.ItemID, p.Title}
			t, ok := titles[tkey]
			if !ok {
				t = len(c.Dict.Titles)
				titles[tkey] = t
				c.Dict.Titles = append(c.Dict.Titles, tkey)
			}
			flags := 0
			if p.Completed {
				flags |= flagCompleted
			}
			if p.Estimated {
				flags |= flagEstimated
			}
			// What the tracker saw live comes first; Silo's history fills in
			// plays it missed.
			client, location, liveMethod, format := -1, -1, -1, -1
			info, _ := clients.Lookup(p.SessionID)
			if info.Client == "" {
				info.Client = p.Client
			}
			if info.Location == "" {
				info.Location = p.Location
			}
			if info.Client != "" {
				client = clientNames.add(&c.Dict.Clients, info.Client)
			}
			if info.Location != "" {
				location = locations.add(&c.Dict.Locations, info.Location)
			}
			if info.Method != "" {
				liveMethod = methods.add(&c.Dict.Methods, info.Method)
			}
			if f, ok := clients.Format(p.FileID); ok {
				i, seen := formats[f]
				if !seen {
					i = len(c.Dict.Formats)
					formats[f] = i
					c.Dict.Formats = append(c.Dict.Formats, f)
				}
				format = i
			}
			c.Plays = append(c.Plays, playRow{
				p.Ended.Unix(), p.Started.Unix(), int64(u), int64(profiles.add(&c.Dict.Profiles, p.Profile)), int64(t),
				int64(series.add(&c.Dict.Series, p.Series)), int64(p.Season), int64(p.Episode),
				int64(types.add(&c.Dict.Types, p.Type)), int64(methods.add(&c.Dict.Methods, p.Method)),
				int64(math.Round(p.Watched)), int64(math.Round(p.Duration)), int64(flags), int64(client), int64(location), int64(liveMethod), int64(format),
			})
		}
		normalize(&c.Dict)
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		if err := json.NewEncoder(zw).Encode(c); err != nil {
			return nil, err
		}
		if err := zw.Close(); err != nil {
			return nil, err
		}
		out = append(out, buf.Bytes())
	}
	return out, nil
}

// normalize replaces nil slices so the page always gets arrays.
func normalize(d *dict) {
	for _, s := range []*[]string{&d.Profiles, &d.Series, &d.Types, &d.Methods, &d.Clients, &d.Locations} {
		if *s == nil {
			*s = []string{}
		}
	}
	if d.Users == nil {
		d.Users = [][2]string{}
	}
	if d.Titles == nil {
		d.Titles = [][2]string{}
	}
	if d.Formats == nil {
		d.Formats = []FileFormat{}
	}
}

// snapshots keeps encoded datasets so a page reads all its chunks from one
// consistent snapshot, even when a sync lands while it loads.
type snapshots struct {
	mu     sync.Mutex
	byID   map[string]*snapshot
	latest *snapshot
}

type snapshot struct {
	id         string
	generation uint64
	clientsKey string
	created    time.Time
	chunks     [][]byte
}

// current returns a snapshot of the store, reusing the latest one while the
// store and the client tracking it was built from are unchanged.
func (s *snapshots) current(store *Store, status Status, feat features, clients *Tracker, opts *Options, now time.Time) (*snapshot, error) {
	generation := store.Generation()
	clientsKey := fmt.Sprintf("%t/%d/%t/%s/%s", feat.Clients, clients.version(), feat.BackfillRunning, feat.ClientsError, opts.key())
	cacheable := status.Ready && status.LastError == ""
	s.mu.Lock()
	s.expireLocked(now)
	if cacheable {
		if l := s.latest; l != nil && l.generation == generation && l.clientsKey == clientsKey &&
			now.Sub(l.created) < time.Minute {
			s.mu.Unlock()
			return l, nil
		}
	}
	s.mu.Unlock()

	plays, generation, seq := store.Since(0)
	id := fmt.Sprintf("%d-%d", generation, now.UnixNano())
	chunks, err := s.encode(id, seq, plays, status, feat, clients, opts, now)
	if err != nil {
		return nil, err
	}
	snap := &snapshot{id: id, generation: generation, clientsKey: clientsKey, created: now, chunks: chunks}
	s.keep(snap, cacheable)
	return snap, nil
}

// since returns the plays the store got after sequence number after, as a
// snapshot of their own (a large one can take more than one chunk). The
// page asks for these while the first read after a plugin start runs.
//
// statusOf is read after the plays: the syncer swaps in a finished read and
// marks itself ready in one step, so a delta read after that swap always
// says ready, and the page reloads everything rather than appending it.
func (s *snapshots) since(store *Store, after uint64, statusOf func() Status, feat features, clients *Tracker, opts *Options, now time.Time) (*snapshot, error) {
	s.mu.Lock()
	s.expireLocked(now)
	s.mu.Unlock()
	plays, generation, seq := store.Since(after)
	status := statusOf()
	id := fmt.Sprintf("%d-%d-since-%d", generation, now.UnixNano(), after)
	chunks, err := s.encode(id, seq, plays, status, feat, clients, opts, now)
	if err != nil {
		return nil, err
	}
	snap := &snapshot{id: id, generation: generation, created: now, chunks: chunks}
	s.keep(snap, false)
	return snap, nil
}

// encode applies the report settings to plays and encodes them as chunks.
func (s *snapshots) encode(id string, seq uint64, plays []Play, status Status, feat features, clients *Tracker, opts *Options, now time.Time) ([][]byte, error) {
	plays, feat.Hidden = opts.apply(plays)
	if opts != nil {
		feat.MinSeconds, feat.IgnoreRules = opts.MinSeconds, len(opts.Ignore)
	}
	if clients != nil {
		feat.MissingFormats = clients.HasMissingFormats(plays)
	}
	return encodeChunks(id, seq, plays, status, feat, clients, now)
}

// keep stores snap for the page's later chunk requests, as the latest
// cacheable one when cacheable, dropping the oldest past keptSnapshots.
func (s *snapshots) keep(snap *snapshot, cacheable bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = map[string]*snapshot{}
	}
	s.byID[snap.id] = snap
	if cacheable {
		s.latest = snap
	}
	for len(s.byID) > keptSnapshots {
		var oldest *snapshot
		for _, v := range s.byID {
			if oldest == nil || v.created.Before(oldest.created) {
				oldest = v
			}
		}
		delete(s.byID, oldest.id)
	}
}

func (s *snapshots) get(id string, now time.Time) *snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expireLocked(now)
	return s.byID[id]
}

func (s *snapshots) expireLocked(now time.Time) {
	for id, v := range s.byID {
		if now.Sub(v.created) > snapshotTTL {
			delete(s.byID, id)
			if s.latest == v {
				s.latest = nil
			}
		}
	}
}

// version changes whenever the tracker learns something; zero without one.
func (t *Tracker) version() uint64 {
	if t == nil {
		return 0
	}
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.changes
}
