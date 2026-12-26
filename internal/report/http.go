package report

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"html/template"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

//go:embed web/index.html web/app.js web/app.css
var webFiles embed.FS

var pageTemplate = template.Must(template.ParseFS(webFiles, "web/index.html"))

// assetVersion busts browser caches when the plugin is updated.
var assetVersion = strconv.FormatInt(time.Now().Unix(), 36)

// waitReadyTimeout is how long GET /data waits for the initial history sync
// before answering with the plays read so far (ready=false); the page shows
// those and polls /status until the read finishes. A small history finishes
// within it and is served whole. Kept well under Silo's 10-second plugin
// route timeout so encoding still fits.
var waitReadyTimeout = 2 * time.Second

// Handler serves the Playback Reporting page and its data (http_routes.v1).
type Handler struct {
	pluginv1.UnimplementedHttpRoutesServer

	Store *Store
	now   func() time.Time
	snaps snapshots

	mu      sync.RWMutex
	ctx     context.Context
	syncer  *Syncer
	tracker *Tracker // nil unless client tracking is on
	formats FormatSource
	// problem, when set, is shown instead of the reports (no API key).
	problem string
	options *Options

	// checker runs the connection check; lastCheck is its latest result.
	checker   func(context.Context) CheckResult
	checkMu   sync.Mutex
	lastCheck *CheckResult

	// State stores saved chart colors; nil in tests that don't need it.
	State       StateStore
	colorMu     sync.Mutex
	savedColors *ColorSettings
}

// SetChecker sets how the page's "Check again" runs the connection check.
func (h *Handler) SetChecker(run func(context.Context) CheckResult) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.checker = run
}

// SetCheck records a check result (the one run at startup).
func (h *Handler) SetCheck(r CheckResult) {
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	h.lastCheck = &r
}

func (h *Handler) latestCheck() *CheckResult {
	h.checkMu.Lock()
	defer h.checkMu.Unlock()
	return h.lastCheck
}

// check runs the connection check again, at most every few seconds.
func (h *Handler) check(ctx context.Context) *pluginv1.HandleHTTPResponse {
	h.mu.RLock()
	run := h.checker
	h.mu.RUnlock()
	if run == nil {
		return jsonResponse(http.StatusServiceUnavailable, []byte(`{"error":"The connection check isn't available until an API key is saved."}`))
	}
	if last := h.latestCheck(); last == nil || h.clock().Sub(last.At) > 3*time.Second {
		h.SetCheck(run(ctx))
	}
	body, _ := json.Marshal(h.latestCheck())
	return jsonResponse(http.StatusOK, body)
}

// SetOptions sets the report settings (hidden plays, colors).
func (h *Handler) SetOptions(o Options) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.options = &o
}

// Configure sets what the handler serves. The host configures the plugin
// before it routes requests, but a later Configure is safe too.
func (h *Handler) Configure(syncer *Syncer, tracker *Tracker, problem string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.syncer, h.tracker, h.problem = syncer, tracker, problem
}

// SetContext sets the lifecycle context for background work started by HTTP
// requests (such as format backfill).
func (h *Handler) SetContext(ctx context.Context) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ctx = ctx
}

// SetFormatSource sets where the format backfill reads the catalog.
func (h *Handler) SetFormatSource(src FormatSource) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.formats = src
}

// handleBackfill starts filling in file formats (POST) or reports how far it
// got (GET).
func (h *Handler) handleBackfill(req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	_, tracker, _ := h.parts()
	h.mu.RLock()
	src := h.formats
	bgCtx := h.ctx
	h.mu.RUnlock()
	if tracker == nil || src == nil {
		return jsonResponse(http.StatusConflict, []byte(`{"error":"Turn on Track clients in the plugin's settings first."}`))
	}
	status := tracker.Backfill()
	switch req.GetMethod() {
	case http.MethodGet, http.MethodHead:
	case http.MethodPost:
		// Same guard as /settings: a cross-site form can't send JSON.
		if ct, _, _ := strings.Cut(header(req, "Content-Type"), ";"); !strings.EqualFold(strings.TrimSpace(ct), "application/json") {
			return jsonResponse(http.StatusUnsupportedMediaType, []byte(`{"error":"Send JSON."}`))
		}
		plays, _ := h.Store.Snapshot()
		status = tracker.StartBackfill(bgCtx, src, plays)
	default:
		return text(http.StatusMethodNotAllowed, "method not allowed")
	}
	body, _ := json.Marshal(status)
	return jsonResponse(http.StatusOK, body)
}

func (h *Handler) parts() (*Syncer, *Tracker, string) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.syncer, h.tracker, h.problem
}

var _ pluginv1.HttpRoutesServer = (*Handler)(nil)

// Handle answers one proxied request. The host already restricts every route
// to administrators; the role header is checked again in case the plugin is
// reached some other way.
func (h *Handler) Handle(ctx context.Context, req *pluginv1.HandleHTTPRequest) (*pluginv1.HandleHTTPResponse, error) {
	if !strings.EqualFold(header(req, "X-Silo-User-Role"), "admin") {
		return text(http.StatusForbidden, "Playback Reporting is for administrators."), nil
	}
	if req.GetPath() == "/settings" {
		return h.handleColors(ctx, req), nil
	}
	if req.GetPath() == "/formats/backfill" {
		return h.handleBackfill(req), nil
	}
	if req.GetMethod() != http.MethodGet && req.GetMethod() != http.MethodHead {
		return text(http.StatusMethodNotAllowed, "method not allowed"), nil
	}
	switch p := req.GetPath(); {
	case p == "/" || p == "":
		return h.page(ctx, req), nil
	case p == "/data":
		return h.data(ctx, req), nil
	case p == "/check":
		return h.check(ctx), nil
	case p == "/status":
		return h.syncStatus(), nil
	case strings.HasPrefix(p, "/assets/"):
		return asset(strings.TrimPrefix(p, "/assets/")), nil
	}
	return text(http.StatusNotFound, "not found"), nil
}

func (h *Handler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

func (h *Handler) page(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	syncer, _, problem := h.parts()
	if syncer != nil {
		syncer.Kick()
	}
	theme := strings.ToLower(header(req, "X-Silo-Theme"))
	if theme != "light" && theme != "dark" {
		theme = ""
	}
	var body bytes.Buffer
	err := pageTemplate.Execute(&body, map[string]any{
		"Theme":   theme,
		"Version": assetVersion,
		"Viewer":  header(req, "X-Silo-User-Name"),
		"Problem": problem,
		"Colors":  h.colors(ctx),
		"Check":   h.latestCheck(),
	})
	if err != nil {
		return text(http.StatusInternalServerError, "page failed to render")
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Body: body.Bytes(), Headers: map[string]string{
		"Content-Type":            "text/html; charset=utf-8",
		"Cache-Control":           "no-store",
		"X-Content-Type-Options":  "nosniff",
		"Content-Security-Policy": "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; object-src 'none'; base-uri 'self'; form-action 'self'",
	}}
}

func (h *Handler) data(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	syncer, tracker, problem := h.parts()
	if problem != "" {
		return jsonResponse(http.StatusServiceUnavailable, []byte(`{"error":`+strconv.Quote(problem)+`}`))
	}
	q := req.GetQuery().AsMap()
	index, _ := strconv.Atoi(stringOf(q["chunk"]))
	var snap *snapshot
	if id := stringOf(q["snapshot"]); id != "" {
		if snap = h.snaps.get(id, h.clock()); snap == nil {
			return jsonResponse(http.StatusGone, []byte(`{"error":"This data snapshot expired. Reload the page."}`))
		}
	} else if since := stringOf(q["since"]); since != "" {
		// Only the plays read after since, while the first read runs.
		after, err := strconv.ParseUint(since, 10, 64)
		if err != nil {
			return jsonResponse(http.StatusBadRequest, []byte(`{"error":"since must be a play number."}`))
		}
		statusOf := func() Status {
			if syncer == nil {
				return Status{}
			}
			return syncer.Status()
		}
		feat := features{Clients: tracker != nil, ClientsError: tracker.LastError()}
		h.mu.RLock()
		opts := h.options
		h.mu.RUnlock()
		if snap, err = h.snaps.since(h.Store, after, statusOf, feat, tracker, opts, h.clock()); err != nil {
			return jsonResponse(http.StatusInternalServerError, []byte(`{"error":"Could not build the report data."}`))
		}
	} else {
		if syncer != nil {
			syncer.WaitReady(ctx, waitReadyTimeout)
		}
		now := h.clock()
		status := Status{}
		if syncer != nil {
			status = syncer.Status()
		}
		feat := features{
			Clients:         tracker != nil,
			ClientsError:    tracker.LastError(),
			BackfillRunning: tracker != nil && tracker.Backfill().Running,
		}
		var err error
		h.mu.RLock()
		opts := h.options
		h.mu.RUnlock()
		if snap, err = h.snaps.current(h.Store, status, feat, tracker, opts, now); err != nil {
			return jsonResponse(http.StatusInternalServerError, []byte(`{"error":"Could not build the report data."}`))
		}
	}
	if index < 0 || index >= len(snap.chunks) {
		return jsonResponse(http.StatusNotFound, []byte(`{"error":"No such chunk."}`))
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Body: snap.chunks[index], Headers: map[string]string{
		"Content-Type":           "application/gzip",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}}
}

// syncStatus reports how far the history sync got, without building report
// data: the page polls it while the first read after a start is running.
func (h *Handler) syncStatus() *pluginv1.HandleHTTPResponse {
	syncer, _, problem := h.parts()
	if problem != "" {
		return jsonResponse(http.StatusServiceUnavailable, []byte(`{"error":`+strconv.Quote(problem)+`}`))
	}
	status := Status{}
	if syncer != nil {
		status = syncer.Status()
	}
	body, _ := json.Marshal(status)
	return jsonResponse(http.StatusOK, body)
}

// handleColors saves the settings picked under Customize (POST, JSON). The
// JSON content type keeps other sites from posting here: a cross-site form
// can't send it without a preflight, which this route doesn't answer, and
// the host's launch cookie is SameSite=Lax.
func (h *Handler) handleColors(ctx context.Context, req *pluginv1.HandleHTTPRequest) *pluginv1.HandleHTTPResponse {
	if req.GetMethod() != http.MethodPost {
		return text(http.StatusMethodNotAllowed, "method not allowed")
	}
	if ct, _, _ := strings.Cut(header(req, "Content-Type"), ";"); !strings.EqualFold(strings.TrimSpace(ct), "application/json") {
		return jsonResponse(http.StatusUnsupportedMediaType, []byte(`{"error":"Send settings as JSON."}`))
	}
	if len(req.GetBody()) > 16<<10 {
		return jsonResponse(http.StatusRequestEntityTooLarge, []byte(`{"error":"Too many colors."}`))
	}
	var in ColorSettings
	if err := json.Unmarshal(req.GetBody(), &in); err != nil {
		return jsonResponse(http.StatusBadRequest, []byte(`{"error":"Those settings could not be read."}`))
	}
	saved, err := h.saveColors(ctx, in)
	if err != nil {
		return jsonResponse(http.StatusInternalServerError, []byte(`{"error":"Silo could not save the settings. Try again."}`))
	}
	body, _ := json.Marshal(saved)
	return jsonResponse(http.StatusOK, body)
}

func asset(name string) *pluginv1.HandleHTTPResponse {
	if name == "" || strings.Contains(name, "..") || path.Clean("/"+name) != "/"+name {
		return text(http.StatusNotFound, "not found")
	}
	body, err := webFiles.ReadFile("web/" + name)
	if err != nil || name == "index.html" {
		return text(http.StatusNotFound, "not found")
	}
	contentType := "application/octet-stream"
	switch path.Ext(name) {
	case ".js":
		contentType = "text/javascript; charset=utf-8"
	case ".css":
		contentType = "text/css; charset=utf-8"
	}
	return &pluginv1.HandleHTTPResponse{StatusCode: http.StatusOK, Body: body, Headers: map[string]string{
		"Content-Type": contentType,
		// The page references assets with a version query, so they can be
		// cached for long.
		"Cache-Control":          "private, max-age=86400",
		"X-Content-Type-Options": "nosniff",
	}}
}

func header(req *pluginv1.HandleHTTPRequest, name string) string {
	for k, v := range req.GetHeaders() {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func text(status int, msg string) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Body: []byte(msg), Headers: map[string]string{
		"Content-Type":           "text/plain; charset=utf-8",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}}
}

func jsonResponse(status int, body []byte) *pluginv1.HandleHTTPResponse {
	return &pluginv1.HandleHTTPResponse{StatusCode: int32(status), Body: body, Headers: map[string]string{
		"Content-Type":           "application/json",
		"Cache-Control":          "no-store",
		"X-Content-Type-Options": "nosniff",
	}}
}
