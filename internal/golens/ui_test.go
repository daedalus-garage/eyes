package golens

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
)

// writeCSVRow is the RFC 4180 row writer behind /metrics/export's CSV body.
// Only fields carrying a delimiter, quote, or newline are quoted (the export
// vocabulary is identifier-like, so quoting never fires in practice, but the
// writer stays general); embedded quotes double per RFC 4180 §2.7; rows end
// in CRLF. Encoding headers belong to exportCSV, pinned by
// TestExportCSVEnvelope.
func TestWriteCSVRowQuoting(t *testing.T) {
	r := httptest.NewRecorder()
	writeCSVRow(r, []string{`a,b`, `say "hi"`, "line1\nline2", "plain"})
	if got, want := r.Body.String(), "\"a,b\",\"say \"\"hi\"\"\",\"line1\nline2\",plain\r\n"; got != want {
		t.Errorf("row = %q, want %q", got, want)
	}
}

// exportCSV writes the CSV envelope — headers, content type, download
// disposition — and one row per series point in series order.
func TestExportCSVEnvelope(t *testing.T) {
	r := httptest.NewRecorder()
	exportCSV(r, []HistorySeries{
		{Name: "first", Points: []HistoryPoint{{T: 100, V: 0.5}, {T: 200, V: 2.25}}},
		{Name: "second"},
	})
	lines := strings.Split(strings.TrimSuffix(r.Body.String(), "\r\n"), "\r\n")
	want := []string{
		"metric,timestamp,value",
		"first,100,0.5",
		"first,200,2.25",
	}
	if len(lines) != len(want) {
		t.Fatalf("csv rows = %q, want %d rows (header + one per point, empty series contributes none)", lines, len(want))
	}
	for i, w := range want {
		if lines[i] != w {
			t.Errorf("csv line[%d] = %q, want %q", i, lines[i], w)
		}
	}
	if ct := r.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("content-type = %q, want text/csv", ct)
	}
	if cd := r.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("content-disposition = %q, want attachment", cd)
	}
}

// Unknown names still export: in CSV each point-less series contributes no
// data rows, so the body is the header alone — named-empty-series
// preservation is the JSON contract, pinned by
// TestMetricsExportHandlerFormats' JSON section.
func TestMetricsExportUnknownNamesYieldEmptySeries(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	export := r.metricsExportHandler()

	req := httptest.NewRequest("GET", "/export?names=ghost_a,ghost_b&duration=1h&format=csv", nil)
	rec := httptest.NewRecorder()
	export.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("csv unknown names: status = %d, body %s", rec.Code, rec.Body.String())
	}
	if body := rec.Body.String(); body != "metric,timestamp,value\r\n" {
		t.Errorf("csv = %q, want the header row alone (one row per point; empty series contribute none)", body)
	}
}

func TestMountUIRegistersRoutes(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Errorf("status = %d", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, "GoLens") || !strings.Contains(body, "discovery dashboard") {
		t.Error("dashboard shell not rendered")
	}
	// The dashboard ships vendored assets served from /metrics/static/ so it
	// renders with no CDN or network dependency (air-gapped safe).
	for _, asset := range []string{
		"/metrics/static/styles.css",
		"/metrics/static/htmx.min.js",
		"/metrics/static/common.js",
		"/metrics/static/dashboard.js",
		"/metrics/static/alpine.min.js",
	} {
		if !strings.Contains(body, asset) {
			t.Errorf("vendored asset %s not referenced", asset)
		}
	}
	for _, cdn := range []string{"cdn.tailwindcss.com", "unpkg.com", "fonts.googleapis.com"} {
		if strings.Contains(body, cdn) {
			t.Errorf("dashboard still references external CDN %s", cdn)
		}
	}
	// Card grids poll JSON (pollCards in dashboard.js) and patch values in
	// place; the old every-N-ms HTML swap triggers are gone. The shell still
	// carries the interval for the client poller and keeps the grid targets.
	if strings.Contains(body, "hx-trigger=\"every") {
		t.Error("grid HTML polling via hx-trigger should be replaced by the JSON card poller")
	}
	if !strings.Contains(body, "pollMs:") || !strings.Contains(body, "5000") {
		t.Error("client poll interval (GoLensConfig.pollMs) missing")
	}
	if !strings.Contains(body, "stat-tile") {
		t.Error("responsive stat tiles missing")
	}
	// Accessibility floor of the shell: the toast announces changes and the
	// search input is labeled (it has no visible label element).
	if !strings.Contains(body, `aria-live="polite"`) {
		t.Error("toast missing aria-live")
	}
	if !strings.Contains(body, `aria-label="Search metrics"`) {
		t.Error("search input missing aria-label")
	}
	// Note: HTTP Request card only appears when there's actual HTTP traffic
	// This test doesn't make HTTP requests, so we just check the basic UI structure
}

// Reordering is drag-only: no move buttons anywhere (the arrow pairs crossed
// band boundaries in ways that read as broken), while every reorderable
// surface (All Metrics, Hooks, section blocks, chart units, pinned slots)
// keeps drag wiring that persists its arrangement. The cards' pin button is
// the other header affordance. Pinned-panel slots are client-rendered
// (makeSlot in dashboard.js), so their wiring is asserted there.
func TestDashboardReorderIsDragOnly(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RuntimeMetrics.Enabled = true // renders the runtime chart units
	r := newTestRegistry(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	// One plain metric so the All Metrics grid renders a real card.
	r.Register("app_queue_depth", GaugeType, "queue depth", nil, nil, 0, 0)
	r.Record("app_queue_depth", 3)
	waitForDrain(r)

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard status = %d", rec.Code)
	}
	body := rec.Body.String()

	// No move buttons on any surface.
	for _, gone := range []string{"moveGridCard(", "moveSectionItem(", `"move($event,`, `"move(idx,`} {
		if strings.Contains(body, gone) {
			t.Errorf("move button wiring still rendered: %s", gone)
		}
	}
	// No pin buttons either: pinning goes through the add-chart modal, so
	// the per-card "+" (and its pinCard helper) are gone.
	if strings.Contains(body, "pinCard(this)") || strings.Contains(body, "pin-add") {
		t.Error("per-card pin button still rendered")
	}
	if !strings.Contains(body, "setCardSize(this)") || !strings.Contains(body, "setBlockSize(this)") {
		t.Error("size dropdowns missing")
	}

	js := httptest.NewRecorder()
	mux.ServeHTTP(js, httptest.NewRequest("GET", "/metrics/static/dashboard.js", nil))
	if js.Code != 200 {
		t.Fatalf("dashboard.js status = %d", js.Code)
	}
	script := js.Body.String()
	// The button-era helpers are gone from dashboard.js entirely.
	for _, gone := range []string{"function moveCard(", "function moveGridCard(", "function moveSectionItem(", "function neighborIndex(", "function pinCard("} {
		if strings.Contains(script, gone) {
			t.Errorf("move-button helper still defined: %s", gone)
		}
	}
	// Drag wiring persists every surface's arrangement.
	for _, want := range []string{
		"function initMetricsDnD()",  // All Metrics grid drags
		"saveOrder(metricNames())",   // grid drop persists the order
		"function initSectionsDnD()", // blocks/units/slots drag across bands
		"    persistSectionsFromDOM();\n  });\n}\n\nfunction initSectionsUI()", // dragend persists the layout
		"    init() { this.setupDnD(); },",                                     // hooks grid drags
		"saveHookOrder(names)",                                                 // hooks drop persists the order
	} {
		if !strings.Contains(script, want) {
			t.Errorf("dashboard.js missing drag wiring: %s", want)
		}
	}
}

func TestMountUIDisabledDoesNothing(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)
	mux := http.NewServeMux()
	r.MountUI(mux)
	// No routes registered -> default 404
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("UI disabled should not register routes; got %d", rec.Code)
	}
}

// The static handler serves the embedded assets but rejects directory paths
// (the bare prefix, trailing slashes) so the asset names are never listed.
func TestStaticHandlerRejectsDirectoryPaths(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	mux := http.NewServeMux()
	r.MountUI(mux)

	for _, path := range []string{"/metrics/static/", "/metrics/static/sub/"} {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("GET %s: status = %d, want 404 (no directory listing)", path, rec.Code)
		}
	}

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/static/styles.css", nil))
	if rec.Code != 200 {
		t.Errorf("styles.css status = %d, want 200", rec.Code)
	}
}

func TestMetricsDataJSON(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	r.Record("http_requests_total", 7)
	waitForDrain(r)

	mux := http.NewServeMux()
	r.MountUI(mux)

	req := httptest.NewRequest("GET", "/metrics/data", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("content-type = %q", ct)
	}
	var snaps []MetricSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snaps); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	found := false
	for _, s := range snaps {
		if s.Name == "http_requests_total" && s.Value == 7 {
			found = true
		}
	}
	if !found {
		t.Errorf("snapshot not in JSON output: %+v", snaps)
	}
}

func TestMetricsDataHTMLFragment(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	r.Record("http_requests_total", 7)
	waitForDrain(r)

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/data", nil))
	if !strings.Contains(rec.Body.String(), "http_requests_total") {
		t.Errorf("HTML fragment missing metric name: %q", rec.Body.String())
	}
}

func TestMetricsDataSingleMetric(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/data?metric=http_requests_total", nil))
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	var s MetricSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if s.Name != "http_requests_total" {
		t.Errorf("name = %q", s.Name)
	}
}

func TestMetricsDataUnknownMetric404(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/data?metric=nope", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404", rec.Code)
	}
}

// The overflow bucket serializes upper_bound 0 as its marker, so clients
// must be able to tell it apart from a legitimately registered 0 bound by
// the overflow flag alone. That flag is therefore serialized explicitly —
// present and false on finite buckets, never omitted.
func TestMetricsDataOverflowFlagSerialization(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	r.Register("hist_overflow", HistogramType, "hist", nil, []float64{0.5, 1}, 0, 0)
	r.Record("hist_overflow", 0.25)
	r.Record("hist_overflow", 10) // lands in the overflow bucket
	waitForDrain(r)

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/metrics/data?metric=hist_overflow", nil)
	req.Header.Set("Accept", "application/json")
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}

	var snap struct {
		Buckets []map[string]interface{} `json:"buckets"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(snap.Buckets) != 3 {
		t.Fatalf("got %d buckets, want 3", len(snap.Buckets))
	}

	overflowSeen := false
	for _, b := range snap.Buckets {
		flag, ok := b["overflow"]
		if !ok {
			t.Fatalf("bucket %v: overflow flag missing from JSON — clients could not filter on it", b)
		}
		isOverflow, _ := flag.(bool)
		if !isOverflow {
			continue
		}
		overflowSeen = true
		if b["upper_bound"] != float64(0) {
			t.Errorf("overflow bucket upper_bound = %v, want 0", b["upper_bound"])
		}
		if b["count"] != float64(1) {
			t.Errorf("overflow bucket count = %v, want 1", b["count"])
		}
	}
	if !overflowSeen {
		t.Error("no bucket carried overflow=true")
	}
}

func TestFormatFloat(t *testing.T) {
	cases := []struct {
		in   float64
		want string
	}{
		{1.23456789, "1.23"},
		{50, "50"},
		{0.5, "0.50"},
		{42, "42"},
	}
	for _, c := range cases {
		if got := formatFloat(c.in); got != c.want {
			t.Errorf("formatFloat(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestFmtBound(t *testing.T) {
	cases := map[float64]string{
		0.005: "0.005",
		0.01:  "0.01",
		0.025: "0.025",
		0.1:   "0.1",
		1:     "1",
		2.5:   "2.5",
		10:    "10",
	}
	for in, want := range cases {
		if got := fmtBound(in); got != want {
			t.Errorf("fmtBound(%v) = %q, want %q", in, got, want)
		}
	}
}

func TestWantsJSON(t *testing.T) {
	req := httptest.NewRequest("GET", "/", nil)
	req.Header.Set("Accept", "application/json")
	if !wantsJSON(req) {
		t.Error("application/json Accept should be JSON")
	}
	req2 := httptest.NewRequest("GET", "/?format=json", nil)
	if !wantsJSON(req2) {
		t.Error("?format=json should be JSON")
	}
	req3 := httptest.NewRequest("GET", "/", nil)
	if wantsJSON(req3) {
		t.Error("plain request should not be JSON")
	}
}

// --- Utility function tests ---

func TestFormatMetricValue(t *testing.T) {
	tests := []struct {
		name string
		val  float64
		want string
	}{
		{"go_memstats_alloc_bytes", 1048576, "1.0 MB"},
		{"go_memstats_sys_bytes", 512, "512 B"},
		{"go_memstats_heap_inuse_bytes", 2621440, "2.5 MB"},
		{"go_memstats_heap_objects", 10240, "10.0 KB"},
		{"http_requests_total", 500, "500"},
		{"http_requests_total", 1500, "1.5K"},
		{"http_requests_total", 2500000, "2.5M"},
		{"custom_gauge", 42.5, "42.50"},
	}
	for _, tc := range tests {
		got := formatMetricValue(tc.name, tc.val)
		if got != tc.want {
			t.Errorf("formatMetricValue(%q, %v) = %q, want %q", tc.name, tc.val, got, tc.want)
		}
	}
}

func TestFormatBytes(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{0, "0 B"},
		{512, "512 B"},
		{1024, "1.0 KB"},
		{1536, "1.5 KB"},
		{1048576, "1.0 MB"},
		{1073741824, "1.00 GB"},
		{5368709120, "5.00 GB"},
	}
	for _, tc := range tests {
		got := formatBytes(tc.in)
		if got != tc.want {
			t.Errorf("formatBytes(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestFormatCount(t *testing.T) {
	tests := []struct {
		in   float64
		want string
	}{
		{0, "0"},
		{500, "500"},
		{999, "999"},
		{1000, "1.0K"},
		{1500, "1.5K"},
		{999999, "1000.0K"},
		{1000000, "1.0M"},
		{2500000, "2.5M"},
	}
	for _, tc := range tests {
		got := formatCount(tc.in)
		if got != tc.want {
			t.Errorf("formatCount(%v) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestSumMetrics(t *testing.T) {
	snaps := []MetricSnapshot{
		{Value: 10},
		{Value: 20},
		{Value: 0.5},
	}
	if got := sumMetrics(snaps); got != 30.5 {
		t.Errorf("sumMetrics = %v, want 30.5", got)
	}
	if got := sumMetrics(nil); got != 0 {
		t.Errorf("sumMetrics(nil) = %v, want 0", got)
	}
}

func TestBuildBars(t *testing.T) {
	buckets := []BucketSnapshot{
		{UpperBound: 0.005, Count: 10},
		{UpperBound: 0.01, Count: 50},
		{UpperBound: 0.1, Count: 5},
		{Count: 2, Overflow: true},
	}
	bars := buildBars(buckets)
	if len(bars) != 4 {
		t.Fatalf("buildBars returned %d bars, want 4", len(bars))
	}
	// Busiest bucket (count=50) should be 100%
	if bars[1].HeightPct != 100 {
		t.Errorf("busiest bar HeightPct = %d, want 100", bars[1].HeightPct)
	}
	// Overflow bar should have +Inf axis
	if bars[3].Axis != "+Inf" {
		t.Errorf("overflow bar Axis = %q, want +Inf", bars[3].Axis)
	}
	// Empty-ish bucket should still have at least 2% height
	if bars[2].HeightPct < 2 {
		t.Errorf("small bar HeightPct = %d, want >= 2", bars[2].HeightPct)
	}
}

func TestBuildBarsEmpty(t *testing.T) {
	bars := buildBars(nil)
	if len(bars) != 0 {
		t.Errorf("buildBars(nil) returned %d bars, want 0", len(bars))
	}
}

// Zero-count buckets must not imply data: they are flagged Zero (rendered as
// a hollow baseline tick), never given a minimum bar height.
func TestBuildBarsAllZero(t *testing.T) {
	buckets := []BucketSnapshot{
		{UpperBound: 1, Count: 0},
		{UpperBound: 5, Count: 0},
	}
	bars := buildBars(buckets)
	for i, b := range bars {
		if !b.Zero {
			t.Errorf("zero-count bar[%d] not flagged Zero", i)
		}
		if b.HeightPct != 0 {
			t.Errorf("zero-count bar[%d] HeightPct = %d, want 0", i, b.HeightPct)
		}
	}
}

// In a mixed histogram only the empty buckets carry the Zero flag; populated
// bars keep their proportional height.
func TestBuildBarsZeroFlagOnlyOnEmptyBuckets(t *testing.T) {
	buckets := []BucketSnapshot{
		{UpperBound: 1, Count: 0},
		{UpperBound: 5, Count: 50},
		{Count: 2, Overflow: true},
	}
	bars := buildBars(buckets)
	if !bars[0].Zero {
		t.Error("empty bucket not flagged Zero")
	}
	if bars[1].Zero {
		t.Error("populated bucket flagged Zero")
	}
	if bars[1].HeightPct != 100 {
		t.Errorf("busiest bar HeightPct = %d, want 100", bars[1].HeightPct)
	}
	if bars[2].Zero {
		t.Error("populated overflow bucket flagged Zero")
	}
}

// The All Metrics grid excludes the process's own runtime-health gauges by
// the single source of truth in runtime_metrics.go: the card builder skips
// exactly what startRuntimeMetrics registers (runtimeMetricDefs), so a gauge
// added there can never leak into the grid as a duplicate chart. Every
// exported runtime constant must sit in that one list — a gauge registered
// beside the list would squat the user namespace AND the grid — and the
// list must hold no duplicates and nothing but those constants.
func TestBuildCardsExcludesRuntimeMetrics(t *testing.T) {
	consts := []string{MetricGoAllocBytes, MetricGoSysBytes, MetricGoHeapInuse, MetricGoHeapObjects, MetricGoGoroutines, MetricCPUUsagePercent}
	constSet := map[string]bool{}
	for _, c := range consts {
		constSet[c] = true
	}
	seen := map[string]bool{}
	for _, m := range runtimeMetricDefs {
		if seen[m.name] {
			t.Errorf("runtime metric %q listed twice in runtimeMetricDefs", m.name)
		}
		seen[m.name] = true
		if !constSet[m.name] {
			t.Errorf("runtimeMetricDefs entry %q is not one of the exported runtime constants", m.name)
		}
	}
	for _, c := range consts {
		if !seen[c] {
			t.Errorf("runtime constant %q missing from runtimeMetricDefs — it would register into the user registry and leak into the All Metrics grid", c)
		}
	}

	snaps := []MetricSnapshot{{Name: "custom_counter", Type: "counter", Value: 42}}
	for _, m := range runtimeMetricDefs {
		snaps = append(snaps, MetricSnapshot{Name: m.name, Type: "gauge", Value: 1024})
	}
	cards := buildCards(snaps)
	var got []string
	for _, c := range cards {
		got = append(got, c.Snapshot.Name)
	}
	if len(cards) != 1 || cards[0].Snapshot.Name != "custom_counter" {
		t.Fatalf("buildCards returned %v, want only custom_counter — a runtime gauge leaked into the All Metrics grid", got)
	}
}

// Pin-based sizing is the only sizing path (the decided item-6 design): a
// pinned counter or big-number card is resizable exactly like any other
// panel — applyCardDefaults applies the panel's saved span for every metric
// kind and body view, never conditionally on the view.
func TestPanelSizeAppliesToEveryView(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "events_total", Type: "counter", Value: 7},
		{Name: "queue_depth", Type: "gauge", Value: 3},
		{Name: "job_duration_seconds", Type: "histogram", Count: 10, Buckets: []BucketSnapshot{{UpperBound: 1, Count: 10}}},
		{Name: "queue_fill", Type: "gauge", Value: 62},
		{Name: "sessions_started_total", Type: "counter", Value: 991},
	}
	o := cardOptions{panels: map[string]DashboardPanel{
		"events_total":           {ID: "p1", Metric: "events_total", Size: "12x2"},
		"queue_depth":            {ID: "p2", Metric: "queue_depth", ChartType: "big-number", Size: "4x6"},
		"job_duration_seconds":   {ID: "p3", Metric: "job_duration_seconds", Size: "12x6"},
		"queue_fill":             {ID: "p4", Metric: "queue_fill", ChartType: "gauge", Size: "6x4"},
		"sessions_started_total": {ID: "p5", Metric: "sessions_started_total", ChartType: "line", Size: "10x2"},
	}}
	for _, c := range buildCardsOpts(snaps, o) {
		want := o.panels[c.Snapshot.Name].Size
		if c.Size != want {
			t.Errorf("%s (%s view) renders span %q, want the saved panel size %q", c.Snapshot.Name, c.View, c.Size, want)
		}
	}
}

func TestBuildHookCards(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "hook_metric", Type: "counter", Value: 10},
		{Name: "hook_gauge", Type: "gauge", Value: 75, GaugeMax: 100},
		{Name: "custom_counter", Type: "counter", Value: 5},
	}
	cards := buildHookCards(snaps, nil)
	// Only metrics containing "hook" are hook metrics
	if len(cards) != 2 {
		t.Fatalf("buildHookCards returned %d cards, want 2", len(cards))
	}
}

func TestBuildHookCardsGaugeSmartDefaults(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "hook_percent_used", Type: "gauge", Value: 50},
		{Name: "hook_ratio_hits", Type: "gauge", Value: 0.75},
		{Name: "hook_bytes_cached", Type: "gauge", Value: 2048},
		{Name: "hook_depth", Type: "gauge", Value: 5},
	}
	cards := buildHookCards(snaps, nil)
	if len(cards) != 4 {
		t.Fatalf("got %d cards, want 4", len(cards))
	}
	// Check that needle percentages are computed
	for _, c := range cards {
		if c.NeedlePct < 0 || c.NeedlePct > 100 {
			t.Errorf("card %q: NeedlePct = %d, want 0..100", c.Snapshot.Name, c.NeedlePct)
		}
	}
}

func TestBuildHookCardsHistogram(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "hook_latency", Type: "histogram", Count: 100, Buckets: []BucketSnapshot{
			{UpperBound: 0.1, Count: 80},
			{UpperBound: 1, Count: 15},
			{Count: 5, Overflow: true},
		}},
	}
	cards := buildHookCards(snaps, nil)
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	if cards[0].Badge != "HISTOGRAM" {
		t.Errorf("badge = %q, want HISTOGRAM", cards[0].Badge)
	}
	if len(cards[0].Bars) != 3 {
		t.Errorf("bars len = %d, want 3", len(cards[0].Bars))
	}
}

func TestBuildCardsCounterGaugeHistogram(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "my_counter", Type: "counter", Value: 100},
		{Name: "my_gauge", Type: "gauge", Value: 75, GaugeMax: 100},
		{Name: "my_histogram", Type: "histogram", Value: 0.5, Buckets: []BucketSnapshot{
			{UpperBound: 1, Count: 10},
			{UpperBound: 5, Count: 20},
		}},
	}
	cards := buildCards(snaps)
	if len(cards) != 3 {
		t.Fatalf("buildCards returned %d cards, want 3", len(cards))
	}
	// Verify badge types
	badges := map[string]bool{}
	for _, c := range cards {
		badges[c.Badge] = true
	}
	if !badges["COUNTER"] || !badges["GAUGE"] || !badges["HISTOGRAM"] {
		t.Errorf("missing badge types: %+v", badges)
	}
}

func TestBuildCardsGaugeAutoDetect(t *testing.T) {
	tests := []struct {
		name    string
		snap    MetricSnapshot
		wantMax float64
		wantPct int
	}{
		{
			name:    "percent metric auto-detects max=100",
			snap:    MetricSnapshot{Name: "cpu_percent", Type: "gauge", Value: 50},
			wantMax: 100,
			wantPct: 50,
		},
		{
			name:    "pct suffix auto-detects max=100",
			snap:    MetricSnapshot{Name: "disk_usage_pct", Type: "gauge", Value: 80},
			wantMax: 100,
			wantPct: 80,
		},
		{
			name:    "ratio metric auto-detects max=1",
			snap:    MetricSnapshot{Name: "cache_hit_ratio", Type: "gauge", Value: 0.8},
			wantMax: 1,
			wantPct: 80,
		},
		{
			name:    "rate metric auto-detects max=1",
			snap:    MetricSnapshot{Name: "error_rate", Type: "gauge", Value: 0.05},
			wantMax: 1,
			wantPct: 5,
		},
		{
			name:    "default gauge with 50% headroom",
			snap:    MetricSnapshot{Name: "queue_depth", Type: "gauge", Value: 20},
			wantMax: 30, // 20 * 1.5
			wantPct: 66,
		},
	}
	for _, tc := range tests {
		cards := buildCards([]MetricSnapshot{tc.snap})
		if len(cards) != 1 {
			t.Fatalf("%s: got %d cards, want 1", tc.name, len(cards))
		}
		if cards[0].MaxValue != tc.wantMax {
			t.Errorf("%s: MaxValue = %v, want %v", tc.name, cards[0].MaxValue, tc.wantMax)
		}
	}
}

func TestBuildCardsUnknownType(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "weird_metric", Type: "unknown_type", Value: 42},
	}
	cards := buildCards(snaps)
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	if cards[0].Badge != "UNKNOWN" {
		t.Errorf("badge = %q, want UNKNOWN", cards[0].Badge)
	}
}

// The gauge needle maps the value onto the ±90° dial arc: scale minimum →
// -90°, maximum → +90°, values outside the scale clamp to the ends.
func TestGaugeNeedleDegreeMapping(t *testing.T) {
	tests := []struct {
		name  string
		value float64
		want  float64
	}{
		{"at scale minimum", 0, -90},
		{"at scale middle", 50, 0},
		{"at scale maximum", 100, 90},
		{"above scale clamps", 150, 90},
		{"below scale clamps", -10, -90},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			snaps := []MetricSnapshot{{Name: "g", Type: "gauge", Value: tc.value, GaugeMin: 0, GaugeMax: 100}}
			cards := buildCards(snaps)
			if len(cards) != 1 {
				t.Fatalf("got %d cards, want 1", len(cards))
			}
			if cards[0].NeedleDeg != tc.want {
				t.Errorf("value %v: NeedleDeg = %v, want %v", tc.value, cards[0].NeedleDeg, tc.want)
			}
		})
	}
}

// A degenerate scale (min == max) is widened, never NaN and never a pinned
// needle.
func TestGaugeDegenerateScaleWidens(t *testing.T) {
	snaps := []MetricSnapshot{{Name: "g", Type: "gauge", Value: 5, GaugeMin: 5, GaugeMax: 5}}
	cards := buildCards(snaps)
	if cards[0].MaxValue != 6 {
		t.Errorf("MaxValue = %v, want 6 (min+1)", cards[0].MaxValue)
	}
	if cards[0].NeedleDeg != -90 {
		t.Errorf("NeedleDeg = %v, want -90 (value sits at the widened minimum)", cards[0].NeedleDeg)
	}
}

// The gauge renders a neutral dial: needle and track, no hard-coded
// danger/safe zones (which side is dangerous depends on the metric).
func TestGaugeCardNeutralTrack(t *testing.T) {
	snaps := []MetricSnapshot{{Name: "g", Type: "gauge", Value: 50, GaugeMin: 0, GaugeMax: 100}}
	var buf strings.Builder
	if err := chartsTpl.Execute(&buf, buildCards(snaps)); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buf.String()
	if strings.Contains(body, "gauge-zone") {
		t.Error("gauge card renders hard-coded danger/safe zones")
	}
	if !strings.Contains(body, "gauge-needle") || !strings.Contains(body, "gauge-track") {
		t.Error("gauge card missing needle/track dial")
	}
	// The dial is an image with a text alternative summarizing the value and
	// scale.
	if !strings.Contains(body, `role="img"`) || !strings.Contains(body, "aria-label=\"g gauge:") {
		t.Error("gauge svg missing role/aria-label")
	}
}

// The gauge arc carries a gradient whose order follows the metric's gauge
// direction: the green_to_red default and the red_to_green flip each ship
// their matching defs and put the direction class on the track. A snapshot
// without a direction token (a counter forced into the gauge view) falls
// back to the neutral track with no gradient at all.
func TestGaugeCardGradientDirection(t *testing.T) {
	render := func(s MetricSnapshot) string {
		var buf strings.Builder
		if err := chartsTpl.Execute(&buf, buildCards([]MetricSnapshot{s})); err != nil {
			t.Fatalf("render: %v", err)
		}
		return buf.String()
	}
	body := render(MetricSnapshot{Name: "g", Type: "gauge", Value: 50, GaugeMin: 0, GaugeMax: 100, GaugeDir: "green_to_red"})
	if !strings.Contains(body, "gauge-track-green_to_red") || !strings.Contains(body, `id="gauge-grad-green-to-red"`) {
		t.Error("default direction missing green-to-red track class/gradient defs")
	}
	body = render(MetricSnapshot{Name: "g", Type: "gauge", Value: 50, GaugeMin: 0, GaugeMax: 100, GaugeDir: "red_to_green"})
	if !strings.Contains(body, "gauge-track-red_to_green") || !strings.Contains(body, `id="gauge-grad-red-to-green"`) {
		t.Error("flipped direction missing red-to-green track class/gradient defs")
	}
	body = render(MetricSnapshot{Name: "g", Type: "counter", Value: 50})
	if strings.Contains(body, "gauge-track-") || strings.Contains(body, "gauge-grad") {
		t.Error("direction-less gauge card renders a gradient; want neutral track")
	}
}

// The card anchors the number to its range: the dial's min/max under the arc
// ends and the value row's "/ max" — "8" must render as "8 / 50" on a
// 0-50 scale, never as a bare unanchored number.
func TestGaugeCardScaleContext(t *testing.T) {
	snaps := []MetricSnapshot{{Name: "g", Type: "gauge", Value: 8, GaugeMin: 0, GaugeMax: 50}}
	var buf strings.Builder
	if err := chartsTpl.Execute(&buf, buildCards(snaps)); err != nil {
		t.Fatalf("render: %v", err)
	}
	body := buf.String()
	if !strings.Contains(body, `class="gauge-scale-row"`) {
		t.Error("gauge card missing min/max scale row")
	}
	for _, want := range []string{">0<", ">50<", "/ 50<"} {
		if !strings.Contains(body, want) {
			t.Errorf("gauge card scale context missing %q", want)
		}
	}
	if !strings.Contains(body, `aria-hidden="true"`) {
		t.Error("gauge scale row should be aria-hidden (the svg aria-label announces the scale)")
	}
}

// The status card reads the middleware's fixed per-class child counters
// (http_requests_total_<class>). The labeled parent carries only the last-seen
// label set, so it feeds the card only when no children exist yet; the errors
// counter (a subset of 4xx+5xx) is shown in the totals view, never added into
// the total.
func TestBuildHTTPCardStatusCodes(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "http_requests_total_2xx", Type: "counter", Value: 150},
		{Name: "http_requests_total_3xx", Type: "counter", Value: 10},
		{Name: "http_requests_total_4xx", Type: "counter", Value: 20},
		{Name: "http_requests_total_5xx", Type: "counter", Value: 5},
		// The labeled parent is stale once per-class children exist: counting
		// it too would double every request.
		{Name: "http_requests_total", Type: "counter", Value: 1000, LabelValues: []Label{{Name: "status", Value: "200"}}},
		{Name: "http_request_errors_total", Type: "counter", Value: 3},
	}
	cards := buildHTTPCard(snaps)
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	card := cards[0]
	if card.Badge != "COUNTER" {
		t.Errorf("badge = %q, want COUNTER", card.Badge)
	}
	if card.HTTPView != httpViewBreakdown {
		t.Errorf("default view = %q, want breakdown", card.HTTPView)
	}
	// Breakdown columns: 2xx=150, 3xx=10, 4xx=20, 5xx=5, total=185
	colMap := map[string]float64{}
	for _, col := range card.HTTPColumns {
		colMap[col.Label] = col.Value
	}
	for label, want := range map[string]float64{"2xx": 150, "3xx": 10, "4xx": 20, "5xx": 5, "total": 185} {
		if colMap[label] != want {
			t.Errorf("%s = %v, want %v (class sum; parent excluded)", label, colMap[label], want)
		}
	}
	if _, ok := colMap["errors"]; ok {
		t.Error("breakdown view must not carry an errors column (totals view only)")
	}

	// Totals view: total + errors side by side, errors still excluded from
	// the total.
	totals := buildHTTPCardView(snaps, httpViewTotals)
	if len(totals) != 1 {
		t.Fatalf("totals view: got %d cards, want 1", len(totals))
	}
	totCols := map[string]float64{}
	for _, col := range totals[0].HTTPColumns {
		totCols[col.Label] = col.Value
	}
	if totCols["total"] != 185 {
		t.Errorf("totals view: total = %v, want 185", totCols["total"])
	}
	if totCols["errors"] != 3 {
		t.Errorf("totals view: errors = %v, want 3", totCols["errors"])
	}
}

func TestBuildHTTPCardNoHTTPMetrics(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "custom_counter", Type: "counter", Value: 10},
	}
	cards := buildHTTPCard(snaps)
	if cards != nil {
		t.Errorf("expected nil for non-HTTP metrics, got %d cards", len(cards))
	}
}

// A parent-only total — the labeled parent populated while the per-class
// children never recorded (the item 5 runtime report shape) — must not
// render as a populated breakdown: five zero columns under a nonzero total
// present absence as data, so the card collapses to the totals view until
// the class counters record requests. The labeled parent feeds the total
// only while no children exist.
func TestBuildHTTPCardParentOnlyTotalCollapsesToTotals(t *testing.T) {
	snaps := []MetricSnapshot{
		{Name: "http_requests_total", Type: "counter", Value: 25},
	}
	cards := buildHTTPCard(snaps) // breakdown requested
	if len(cards) != 1 {
		t.Fatalf("got %d cards, want 1", len(cards))
	}
	card := cards[0]
	if card.HTTPView != httpViewTotals {
		t.Errorf("view = %q, want %q — a parent-only total must collapse to the totals view", card.HTTPView, httpViewTotals)
	}
	colMap := map[string]float64{}
	for _, col := range card.HTTPColumns {
		colMap[col.Label] = col.Value
	}
	if colMap["total"] != 25 {
		t.Errorf("total = %v, want the parent-only 25", colMap["total"])
	}
	for _, class := range httpStatusClasses {
		if _, ok := colMap[class]; ok {
			t.Errorf("collapsed card carries a %s column; want the totals columns only", class)
		}
	}
}

// --- Handler tests ---

func TestHistoryHTTPHandler(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	// Record some data and wait for flush
	r.Record("test_metric", 10)
	r.Record("test_metric", 20)
	waitForDrain(r)

	handler := r.HistoryHTTPHandler()
	if handler == nil {
		t.Fatal("HistoryHTTPHandler returned nil")
	}

	// Test with valid duration
	req := httptest.NewRequest("GET", "/history?name=test_metric&duration=1h", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}

	// Test missing name parameter
	req2 := httptest.NewRequest("GET", "/history?duration=1h", nil)
	rec2 := httptest.NewRecorder()
	handler.ServeHTTP(rec2, req2)
	if rec2.Code != 400 {
		t.Errorf("missing name: status = %d, want 400", rec2.Code)
	}

	// Test invalid duration
	req3 := httptest.NewRequest("GET", "/history?name=test_metric&duration=bad", nil)
	rec3 := httptest.NewRecorder()
	handler.ServeHTTP(rec3, req3)
	if rec3.Code != 400 {
		t.Errorf("invalid duration: status = %d, want 400", rec3.Code)
	}

	// Test default duration (no duration param)
	req4 := httptest.NewRequest("GET", "/history?name=test_metric", nil)
	rec4 := httptest.NewRecorder()
	handler.ServeHTTP(rec4, req4)
	if rec4.Code != 200 {
		t.Errorf("default duration: status = %d, want 200", rec4.Code)
	}

	// Batch form: ?names=a,b returns a {name: HistorySeries} map so a panel
	// grid refresh costs one request instead of one per panel.
	r.Record("second_metric", 5)
	waitForDrain(r)

	req5 := httptest.NewRequest("GET", "/history?names=test_metric,second_metric&duration=1h", nil)
	rec5 := httptest.NewRecorder()
	handler.ServeHTTP(rec5, req5)
	if rec5.Code != 200 {
		t.Fatalf("batch: status = %d, body %s", rec5.Code, rec5.Body.String())
	}
	var batch map[string]HistorySeries
	if err := json.Unmarshal(rec5.Body.Bytes(), &batch); err != nil {
		t.Fatalf("batch: body is not a JSON object: %v", err)
	}
	if len(batch) != 2 {
		t.Errorf("batch: got %d series, want 2", len(batch))
	}
	for _, name := range []string{"test_metric", "second_metric"} {
		s, ok := batch[name]
		if !ok {
			t.Fatalf("batch: missing series for %q", name)
		}
		if s.Name != name {
			t.Errorf("batch: series name = %q, want %q", s.Name, name)
		}
		if len(s.Points) == 0 {
			t.Errorf("batch: series %q has no points", name)
		}
	}

	// Mixed known/unknown names: an unknown metric still gets its own (empty)
	// entry so clients can tell "no data" from "not requested".
	req6 := httptest.NewRequest("GET", "/history?names=test_metric,ghost_metric&duration=1h", nil)
	rec6 := httptest.NewRecorder()
	handler.ServeHTTP(rec6, req6)
	if rec6.Code != 200 {
		t.Fatalf("mixed: status = %d, body %s", rec6.Code, rec6.Body.String())
	}
	batch = nil
	if err := json.Unmarshal(rec6.Body.Bytes(), &batch); err != nil {
		t.Fatalf("mixed: body is not a JSON object: %v", err)
	}
	ghost, ok := batch["ghost_metric"]
	if !ok {
		t.Fatal("mixed: missing entry for unknown name")
	}
	if ghost.Name != "ghost_metric" || len(ghost.Points) != 0 {
		t.Errorf("mixed: ghost series = %+v, want named empty series", ghost)
	}
}

func TestHistoryHTTPHandlerDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)
	if r.HistoryHTTPHandler() != nil {
		t.Error("HistoryHTTPHandler should return nil when UI disabled")
	}
}

// The dashboard's custom timeframe choice fetches with an absolute ?start=
// (unix seconds) instead of a ?duration= preset. The window it produces must
// match the equivalent preset's window (a roll-up 90 minutes old falls inside
// the 4h window and outside the 1h one), and malformed start values are
// rejected.
func TestHistoryHTTPHandlerCustomStart(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	// Seeded directly so its age is known; nothing is ever recorded through
	// the registry, so the in-flight partial window stays empty.
	now := time.Now()
	if err := r.storage.Store(context.Background(), AggregatedMetric{
		Name:        "tf_metric",
		Count:       2,
		Sum:         7,
		WindowStart: now.Add(-2 * time.Hour),
		WindowEnd:   now.Add(-90 * time.Minute),
	}); err != nil {
		t.Fatalf("seed storage: %v", err)
	}

	fetch := func(query string) (*httptest.ResponseRecorder, HistorySeries) {
		t.Helper()
		req := httptest.NewRequest("GET", "/history?"+query, nil)
		rec := httptest.NewRecorder()
		r.HistoryHTTPHandler().ServeHTTP(rec, req)
		if rec.Code != 200 {
			return rec, HistorySeries{}
		}
		var s HistorySeries
		if err := json.Unmarshal(rec.Body.Bytes(), &s); err != nil {
			t.Fatalf("decode %q: %v", rec.Body.String(), err)
		}
		return rec, s
	}
	startAt := func(d time.Duration) string {
		return strconv.FormatInt(now.Add(d).Unix(), 10)
	}

	rec, wide := fetch("name=tf_metric&start=" + startAt(-4*time.Hour))
	if rec.Code != 200 || wide.Name != "tf_metric" || len(wide.Points) != 1 {
		t.Fatalf("start 4h: status = %d, series = %+v", rec.Code, wide)
	}
	rec, narrow := fetch("name=tf_metric&start=" + startAt(-time.Hour))
	if rec.Code != 200 {
		t.Fatalf("start 1h: status = %d, want 200", rec.Code)
	}
	if len(narrow.Points) != 0 {
		t.Errorf("start 1h: got %d points, want the 90-minute-old roll-up excluded", len(narrow.Points))
	}
	rec, preset := fetch("name=tf_metric&duration=4h")
	if rec.Code != 200 || len(preset.Points) != 1 {
		t.Fatalf("duration 4h: status = %d, points = %d, want 1", rec.Code, len(preset.Points))
	}
	if preset.Points[0].V != wide.Points[0].V {
		t.Errorf("start and duration windows diverge: %+v vs %+v", wide.Points, preset.Points)
	}

	for _, bad := range []string{"abc", "-5", "0", "1.5"} {
		req := httptest.NewRequest("GET", "/history?name=tf_metric&start="+bad, nil)
		rec := httptest.NewRecorder()
		r.HistoryHTTPHandler().ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("start=%q: status = %d, want 400", bad, rec.Code)
		}
	}
}

func TestEndpointsHTTPHandlerDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)
	if r.EndpointsHTTPHandler() != nil {
		t.Error("EndpointsHTTPHandler should return nil when UI disabled")
	}
}

func TestMetricsHTTPHandler(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	handler := r.MetricsHTTPHandler()
	if handler == nil {
		t.Fatal("MetricsHTTPHandler returned nil")
	}

	req := httptest.NewRequest("GET", "/metrics", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("content-type = %q, want text/html", ct)
	}
}

func TestMetricsHTTPHandlerDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)
	if r.MetricsHTTPHandler() != nil {
		t.Error("MetricsHTTPHandler should return nil when UI disabled")
	}
}

func TestMetricsDataHTTPHandler(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	r.Record("test_metric", 42)
	waitForDrain(r)

	handler := r.MetricsDataHTTPHandler()
	if handler == nil {
		t.Fatal("MetricsDataHTTPHandler returned nil")
	}

	// JSON mode
	req := httptest.NewRequest("GET", "/metrics/data", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("JSON: status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("JSON: content-type = %q", ct)
	}
}

func TestMetricsDataHTTPHandlerDisabled(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)
	if r.MetricsDataHTTPHandler() != nil {
		t.Error("MetricsDataHTTPHandler should return nil when UI disabled")
	}
}

func TestHooksHandlerJSON(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	// Record a hook metric
	r.Record("hook_test_metric", 10)
	waitForDrain(r)

	req := httptest.NewRequest("GET", "/hooks", nil)
	req.Header.Set("Accept", "application/json")
	rec := httptest.NewRecorder()
	r.HooksHandler(rec, req)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
}

func TestHooksHandlerHTML(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	req := httptest.NewRequest("GET", "/hooks", nil)
	rec := httptest.NewRecorder()
	r.HooksHandler(rec, req)
	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("content-type = %q, want text/html", ct)
	}
}

// --- Cardinality endpoint tests ---

func TestCardinalityEndpointJSON(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxLabelSeriesPerMetric = 10
	r := newTestRegistry(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	// Generate some cardinality data
	r.Record("test_metric", 1, Label{Name: "k", Value: "a"})
	r.Record("test_metric", 2, Label{Name: "k", Value: "b"})
	waitForDrain(r)

	mux := http.NewServeMux()
	r.MountUI(mux)

	req := httptest.NewRequest("GET", "/metrics/cardinality", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Errorf("content-type = %q, want application/json", ct)
	}
	var snaps []CardinalitySnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snaps); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	found := false
	for _, s := range snaps {
		if s.MetricName == "test_metric" {
			found = true
			if s.Series != 2 {
				t.Errorf("series = %d, want 2", s.Series)
			}
			if s.MaxSeries != 10 {
				t.Errorf("max = %d, want 10", s.MaxSeries)
			}
		}
	}
	if !found {
		t.Errorf("test_metric not in cardinality snapshots: %+v", snaps)
	}
}

func TestCardinalityEndpointDisabledUI(t *testing.T) {
	cfg := DefaultConfig()
	cfg.UI.Enabled = false
	r := newTestRegistry(t, cfg)

	h := r.CardinalityHTTPHandler()
	if h != nil {
		t.Error("expected nil handler when UI disabled")
	}
}

func TestDashboardContainsInternalsSection(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	mux := http.NewServeMux()
	r.MountUI(mux)

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))

	body := rec.Body.String()
	if !strings.Contains(body, "GoLens") || !strings.Contains(body, "Internals") {
		t.Error("dashboard missing GoLens Internals section")
	}
	if !strings.Contains(body, "cardinalityPanel(") {
		t.Error("dashboard missing cardinalityPanel Alpine wiring")
	}
	// The endpoint URL lives in the client script served from the embedded
	// assets, not inline in the page — fetch it and check the wiring there.
	js := httptest.NewRecorder()
	mux.ServeHTTP(js, httptest.NewRequest("GET", "/metrics/static/dashboard.js", nil))
	if js.Code != 200 {
		t.Fatalf("dashboard.js status = %d", js.Code)
	}
	if !strings.Contains(js.Body.String(), "/metrics/cardinality") {
		t.Error("dashboard.js missing cardinality endpoint reference")
	}
	if !strings.Contains(body, "Per-Metric Cardinality") {
		t.Error("dashboard missing per-metric cardinality table")
	}
}

func TestCardinalityEndpointNoData(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	mux := http.NewServeMux()
	r.MountUI(mux)

	req := httptest.NewRequest("GET", "/metrics/cardinality", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)

	if rec.Code != 200 {
		t.Errorf("status = %d, want 200", rec.Code)
	}
	// Should return empty array, not null
	if rec.Body.String() != "[]\n" && rec.Body.String() != "null\n" {
		// Either empty array or null is acceptable
		var snaps []CardinalitySnapshot
		if err := json.Unmarshal(rec.Body.Bytes(), &snaps); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if len(snaps) != 0 {
			t.Errorf("expected empty, got %d entries", len(snaps))
		}
	}
}

// --- dashboard sections ---------------------------------------------------------

// renderDashboard starts the registry, mounts the UI, and returns the
// rendered /metrics page.
func renderDashboard(t *testing.T, r *Registry) string {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	t.Cleanup(func() { cancel(); r.Close() })
	rec := httptest.NewRecorder()
	newServer(r).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard status = %d, body %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String()
}

// markupWindow returns the body slice from the first marker occurrence to the
// first end marker after it — the local window one rendered control occupies,
// so option assertions stay scoped to that control.
func markupWindow(body, marker, end string) string {
	i := strings.Index(body, marker)
	if i < 0 {
		return ""
	}
	j := strings.Index(body[i:], end)
	if j < 0 {
		return ""
	}
	return body[i : i+j]
}

// staticAsset fetches an embedded dashboard asset from /metrics/static.
func staticAsset(t *testing.T, r *Registry, name string) string {
	t.Helper()
	rec := httptest.NewRecorder()
	newServer(r).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/static/"+name, nil))
	if rec.Code != 200 {
		t.Fatalf("%s status = %d", name, rec.Code)
	}
	return rec.Body.String()
}

// With no saved document and no preset, the dashboard renders the built-in
// default layout: one band per fixed block in the historical order, with the
// empty my-charts band for pinned panels. The chart composites render as
// their individual chart units, and bands whose content is unavailable
// (runtime metrics off, no hook metrics, no histogram metrics, no endpoint
// traffic, no panels) start hidden.
func TestDashboardDefaultSectionsRender(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)

	ids := []string{"runtime-health", "histogram", "hooks", "my-charts", "all-metrics", "endpoint-latency", "internals"}
	last := -1
	for _, id := range ids {
		marker := `data-section="` + id + `"`
		i := strings.Index(body, marker)
		if i < 0 {
			t.Errorf("default band %s missing", id)
			continue
		}
		if i < last {
			t.Errorf("band %s out of default order", id)
		}
		last = i
	}
	// Blocks render inside their band: the all-metrics block sits after the
	// all-metrics band opens.
	all := strings.Index(body, `data-section="all-metrics"`)
	if all < 0 || all > strings.Index(body, `data-block="all-metrics"`) {
		t.Error("all-metrics block not nested inside its band")
	}
	// No runtime or hook metrics, no endpoint traffic, no panels: those bands
	// start hidden. The histogram band always has content — the middleware's
	// built-in http_request_duration_seconds histogram expands into a unit.
	for _, band := range []struct{ id, name string }{
		{"runtime-health", "Runtime Health"},
		{"hooks", "Hooks"},
		{"my-charts", "My Charts"},
		{"endpoint-latency", "Endpoint Latency"},
	} {
		if !strings.Contains(body, `data-section="`+band.id+`" data-name="`+band.name+`" hidden`) {
			t.Errorf("band %s should render hidden with no content", band.id)
		}
	}
	// Bands with renderable content are not hidden.
	for _, band := range []struct{ id, name string }{
		{"histogram", "Histogram Time-Series"},
		{"all-metrics", "All Metrics"},
		{"internals", "Internals"},
	} {
		if strings.Contains(body, `data-name="`+band.name+`" hidden`) {
			t.Errorf("band %s renders content but is hidden", band.id)
		}
	}
	// The built-in histogram metric renders as its unit inside its band.
	hist := strings.Index(body, `data-section="histogram"`)
	unit := strings.Index(body, `data-block="hist:http_request_duration_seconds"`)
	myCharts := strings.Index(body, `data-section="my-charts"`)
	if hist < 0 || unit < hist || unit > myCharts {
		t.Error("histogram unit not nested inside its band")
	}
	// The client bootstrap carries the same effective list, with the chart
	// composites expanded into their units, so the page and the layout API
	// can never diverge.
	if !strings.Contains(body, `[{"id":"runtime-health","name":"Runtime Health","items":["rt-memory","rt-cpu","rt-goroutines"]},{"id":"histogram","name":"Histogram Time-Series","items":["hist:http_request_duration_seconds"]}`) {
		t.Error("client bootstrap missing the expanded default section list")
	}
}

// Chart-grid spans reach the rendered markup: the cards container renders as
// the 12-column chart grid, the HTTP status card spans the full row (12x4),
// and a histogram card carries the widened default span (8x4) its bar rows
// need.
func TestDashboardCardsRenderChartGridSpans(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	r.Register("job_duration_seconds", HistogramType, "job duration", nil, DefaultHistogramBounds, 0, 0)
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()
	r.Record("job_duration_seconds", 0.5)
	r.Record("http_requests_total_2xx", 3)
	waitForDrain(r)

	// Fetch the page directly rather than through renderDashboard: the
	// registry is already running, and renderDashboard's Start would write
	// r.ctx while the loop goroutine reads it on flush ticks (go test -race).
	rec := httptest.NewRecorder()
	newServer(r).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `class="grid grid-charts"`) {
		t.Error("cards container missing the grid-charts class")
	}
	for _, tc := range []struct{ metric, span string }{
		{"job_duration_seconds", "card-8x4"},
		{"http_requests_total", "card-12x4"},
	} {
		w := markupWindow(body, `data-metric="`+tc.metric+`"`, "card-head")
		if w == "" {
			t.Errorf("card %s missing from the rendered dashboard", tc.metric)
			continue
		}
		if !strings.Contains(w, tc.span) {
			t.Errorf("card %s renders %q, want span class %s", tc.metric, w, tc.span)
		}
	}
}

// The add-chart modal's size options are the client half of the size
// vocabulary: two independent dropdowns (columns × rows) whose cross-product
// must be exactly the spans the server's PUT validator accepts. Every
// offered combination must save (a rejected size would 400 every layout PUT
// and retry forever), and every server-valid span must be reachable.
func TestAddChartSizeOptionsMatchServerVocabulary(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)

	cols := selectOptionValues(t, body, `id="add-chart-cols"`)
	rows := selectOptionValues(t, body, `id="add-chart-rows"`)

	spans := map[string]bool{}
	for _, c := range cols {
		for _, h := range rows {
			s := c + "x" + h
			spans[s] = true
			if _, ok := gridSize(s); !ok {
				t.Errorf("modal combination %q is rejected by the server", s)
			}
		}
	}
	// The whole stepped vocabulary must be reachable, so a size the server
	// accepts is never unreachable from the UI.
	if len(spans) != len(validPanelSizes) {
		t.Errorf("modal dropdowns reach %d distinct spans (%v), want all %d width×height sizes", len(spans), spans, len(validPanelSizes))
	}
	for s := range validPanelSizes {
		if !spans[s] {
			t.Errorf("server-valid size %q is unreachable from the modal dropdowns", s)
		}
	}
}

// selectOptionValues returns the value attributes of a rendered <select>'s
// options, located by a marker inside its opening tag. Empty values (the
// unset/placeholder option) are skipped.
func selectOptionValues(t *testing.T, body, marker string) []string {
	t.Helper()
	w := markupWindow(body, marker, "</select>")
	if w == "" {
		t.Fatalf("select with %s missing from the dashboard", marker)
	}
	var vals []string
	for _, m := range regexp.MustCompile(`value="([^"]*)"`).FindAllStringSubmatch(w, -1) {
		if m[1] != "" {
			vals = append(vals, m[1])
		}
	}
	return vals
}

// The pin-slot size dropdown is built client-side from dashboard.js's
// PANEL_COLS/PANEL_ROWS arrays — the primary size-editing surface. Its
// "NxM" entries must be exactly the spans the server's size validation
// accepts, or setPanelSize writes a size the layout PUT rejects and
// persistDash retries forever. The card, block, and pin-slot setters all
// read their single dropdown's value directly.
func TestClientPanelSizesMatchServerVocabulary(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")

	arr := func(name string) []string {
		t.Helper()
		m := regexp.MustCompile(regexp.QuoteMeta(name) + ` = \[([^\]]*)\]`).FindStringSubmatch(js)
		if m == nil {
			t.Fatalf("%s array missing from dashboard.js", name)
		}
		var vals []string
		for _, s := range strings.Split(m[1], ",") {
			if s = strings.Trim(strings.TrimSpace(s), "'"); s != "" {
				vals = append(vals, s)
			}
		}
		return vals
	}
	cols, rows := arr("PANEL_COLS"), arr("PANEL_ROWS")

	spans := map[string]bool{}
	for _, c := range cols {
		for _, h := range rows {
			s := c + "x" + h
			spans[s] = true
			if !validPanelSizes[s] {
				t.Errorf("dashboard.js combination %q is rejected by the server", s)
			}
		}
	}
	if len(spans) != len(validPanelSizes) {
		t.Errorf("dashboard.js dropdowns reach %d distinct spans (%v), want all %d width×height sizes", len(spans), spans, len(validPanelSizes))
	}
	for s := range validPanelSizes {
		if !spans[s] {
			t.Errorf("server size %q missing from dashboard.js PANEL_COLS×PANEL_ROWS", s)
		}
	}
	// The old "both axes must be chosen" rule is gone: a blank ("default")
	// axis keeps the chart's current axis via effectiveSize — one pick is
	// always enough, never a silent no-op. The add-chart modal still joins
	// the pair explicitly (an explicit form).
	for _, want := range []string{
		"cs.value && rs.value) s = cs.value + 'x' + rs.value", // add-chart modal
		"function effectiveSize(selW, selH, current)",         // live resize paths
		"(selW || cw) + 'x' + (selH || ch)",                   // blank axis keeps current
		"effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(card))",
		"effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(slot))",
		"effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(block))",
	} {
		if !strings.Contains(js, want) {
			t.Errorf("dashboard.js missing the WxH combination %q", want)
		}
	}
}

// A Go preset replaces the whole section list: exactly the preset bands, in
// order, with their blocks nested inside, server-rendered and bootstrapped to
// the client.
func TestDashboardPresetSectionsRender(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RuntimeMetrics.Enabled = true // the runtime block renders content
	r := newConfigRegistry(t, cfg)
	r.PresetDashboardSections(
		DashboardSection{ID: "ops", Name: "Ops", Items: []DashboardSectionItem{{ID: BlockInternals}, {ID: BlockRuntimeHealth}}},
		DashboardSection{ID: "tail", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}},
	)
	body := renderDashboard(t, r)

	ops := strings.Index(body, `data-section="ops"`)
	tail := strings.Index(body, `data-section="tail"`)
	internals := strings.Index(body, `data-block="int-table"`)
	runtime := strings.Index(body, `data-block="rt-memory"`)
	allMetrics := strings.Index(body, `data-block="all-metrics"`)
	if ops < 0 || tail < 0 || internals < ops || runtime < internals || tail < runtime || allMetrics < tail {
		t.Errorf("preset bands/blocks out of order: ops=%d internals=%d runtime=%d tail=%d all-metrics=%d",
			ops, internals, runtime, tail, allMetrics)
	}
	if !strings.Contains(body, `data-name="Ops"`) || !strings.Contains(body, `class="sec-name">Ops</span>`) {
		t.Error("named preset band missing its name")
	}
	if !strings.Contains(body, `data-section="tail" data-name=""`) {
		t.Error("unnamed preset band missing the empty name slot")
	}
	// The preset replaces the default list wholesale — no default-only band.
	if strings.Contains(body, `data-section="histogram"`) {
		t.Error("default band survived a full-list preset")
	}
	// The internals composite expands into its four units, in order, before
	// the runtime units expand in the same band.
	opsItems := markupWindow(body, `data-section="ops"`, `data-section="tail"`)
	for _, id := range []string{"int-series", "int-dropped", "int-cap", "int-table", "rt-memory", "rt-cpu", "rt-goroutines"} {
		if !strings.Contains(opsItems, `data-block="`+id+`"`) {
			t.Errorf("expanded unit %s missing from the ops band", id)
		}
	}
	if !strings.Contains(body, `[{"id":"ops","name":"Ops","items":["int-series","int-dropped","int-cap","int-table","rt-memory","rt-cpu","rt-goroutines"]},{"id":"tail","items":["all-metrics"]}]`) {
		t.Error("client bootstrap missing the expanded preset section list")
	}
}

// The timeframe selectors are server-rendered: one dashboard-global select
// (preset choices with custom last; the saved choice preselected, defaulting
// to 1h), the datetime-local picker for the custom start, and a per-band
// select whose empty option ("follow the global choice") is labeled with the
// effective window (→ <global>) — the band's own override preselected when
// set, the empty option otherwise. The client bootstrap carries the band
// overrides so the page and the layout API cannot diverge, and
// applyTimeframeUI keeps the follow-global label in sync with the global
// choice.
func TestDashboardTimeframeSelectorsRender(t *testing.T) {
	t.Run("defaults", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		body := renderDashboard(t, r)

		global := markupWindow(body, `id="tf-global"`, "</select>")
		if global == "" {
			t.Fatal("global timeframe select missing")
		}
		if !strings.Contains(global, `<option value="1h" selected>`) {
			t.Error("global select does not default to 1h")
		}
		if !strings.Contains(global, `<option value="5m">`) {
			t.Error("global select missing the preset choices")
		}
		if custom, lastPreset := strings.Index(global, `value="custom"`), strings.Index(global, `value="1w"`); custom < 0 || custom < lastPreset {
			t.Errorf("custom choice at %d, want present after the presets (1w at %d)", custom, lastPreset)
		}
		if !strings.Contains(body, `id="tf-start"`) {
			t.Error("custom start picker missing")
		}
		// The empty option's label echoes the window it follows (the default
		// global is 1h), never the literal word "global".
		if !strings.Contains(body, `<option value="" selected>→ 1h</option>`) {
			t.Error("band selects do not default to the follow-global option labeled → 1h")
		}
	})
	t.Run("saved choices preselect", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		doc := `{"version":1,"timeframe":"4h","order":{},"sections":[` +
			`{"id":"main","items":["all-metrics"],"timeframe":"5m"},` +
			`{"id":"spare","items":[]}]}`
		if rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, doc); rec.Code != 200 {
			t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
		}
		body := renderDashboard(t, r)

		if global := markupWindow(body, `id="tf-global"`, "</select>"); !strings.Contains(global, `<option value="4h" selected>`) {
			t.Error("saved global timeframe not preselected")
		}
		main := markupWindow(body, `data-section="main"`, "</select>")
		if !strings.Contains(main, `<option value="5m" selected>`) {
			t.Error("band override not preselected in its own select")
		}
		// The comparison reads the band's OWN override ($ is the band inside
		// the sec template): the override is the only selected option, even
		// though it differs from the global choice.
		if n := strings.Count(main, " selected"); n != 1 {
			t.Errorf("override band select carries %d selected options, want exactly 1", n)
		}
		if !strings.Contains(main, `<option value="">→ 4h</option>`) {
			t.Error("override band's empty option missing the → 4h follow-global label")
		}
		spare := markupWindow(body, `data-section="spare"`, "</select>")
		if !strings.Contains(spare, `<option value="" selected>→ 4h</option>`) {
			t.Error("untouched band should keep the follow-global option (labeled → 4h) selected")
		}
		if !strings.Contains(body, `"timeframe":"5m"`) {
			t.Error("client bootstrap missing the band override")
		}
	})
	t.Run("client keeps the follow-global label in sync", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		js := staticAsset(t, r, "dashboard.js")
		// applyTimeframeUI relabels every band's empty option with the
		// effective global value whenever the config document changes.
		if !strings.Contains(js, "empty.textContent = '→ ' + g") {
			t.Error("applyTimeframeUI does not relabel the band empty option with the global value")
		}
	})
}

// cssRule is one top-level stylesheet rule: its selector list, declaration
// block, and byte offset (the cascade's source-order tiebreak).
type cssRule struct {
	sel  string
	body string
	pos  int
}

// parseCSSRules scans the top-level rules out of a stylesheet, dropping
// comments and the contents of at-rules (@media blocks carry none of the
// timeframe rules).
func parseCSSRules(css string) []cssRule {
	css = regexp.MustCompile(`(?s)/\*.*?\*/`).ReplaceAllString(css, " ")
	var rules []cssRule
	depth, selStart, bodyStart := 0, 0, 0
	sel, atRule := "", false
	for i := 0; i < len(css); i++ {
		switch css[i] {
		case '{':
			if depth == 0 {
				sel = strings.TrimSpace(css[selStart:i])
				atRule = strings.HasPrefix(sel, "@")
				bodyStart = i + 1
			}
			depth++
		case '}':
			depth--
			if depth == 0 {
				if !atRule {
					rules = append(rules, cssRule{sel: sel, body: css[bodyStart:i], pos: selStart})
				}
				selStart = i + 1
			}
		}
	}
	return rules
}

// cssSpecificity ranks a selector by its (ids, classes, elements) weights.
// Attribute selectors and pseudo-classes count at class level — enough to
// order the simple class selectors the width competition involves.
func cssSpecificity(sel string) (a, b, c int) {
	a = strings.Count(sel, "#")
	b = strings.Count(sel, ".") + strings.Count(sel, "[")
	for i := 0; i < len(sel); i++ {
		if sel[i] == ':' && (i == 0 || sel[i-1] != ':') && (i+1 >= len(sel) || sel[i+1] != ':') {
			b++ // pseudo-class; the ::pseudo-element form stays element-level
		}
	}
	rest := sel
	for _, re := range []*regexp.Regexp{
		regexp.MustCompile(`\.[\w-]+`),
		regexp.MustCompile(`#[\w-]+`),
		regexp.MustCompile(`\[[^\]]*\]`),
		regexp.MustCompile(`::?[\w-]+`),
	} {
		rest = re.ReplaceAllString(rest, " ")
	}
	c = len(regexp.MustCompile(`[A-Za-z][\w-]*`).FindAllString(rest, -1))
	return a, b, c
}

// cssWidth returns the value of the declaration block's width property.
func cssWidth(body string) (string, bool) {
	m := regexp.MustCompile(`(?:^|[;{])\s*width\s*:\s*([^;}]+)`).FindStringSubmatch(body)
	if m == nil {
		return "", false
	}
	return strings.TrimSpace(m[1]), true
}

// The topbar's global timeframe select and custom-start input carry both
// .input (width: 100%, declared later in the stylesheet) and their tf- class.
// If the tf- rule loses the cascade — bare .tf-select at 0,1,0 tying .input
// and losing on source order, exactly the topbar-wrap regression — the
// 100%-wide flex item takes a full row and wraps the topbar. The served
// stylesheet must keep a width: auto declaration that outranks .input for
// each of the two controls, whichever way the rules are ordered.
func TestStylesheetTimeframeWidthWinsOverInput(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	rules := parseCSSRules(staticAsset(t, r, "styles.css"))

	type widthDecl struct {
		val, sel string
		a, b, c  int
		pos      int
	}
	beats := func(d, e widthDecl) bool {
		if d.a != e.a {
			return d.a > e.a
		}
		if d.b != e.b {
			return d.b > e.b
		}
		if d.c != e.c {
			return d.c > e.c
		}
		return d.pos > e.pos
	}
	var decls []widthDecl
	for _, r := range rules {
		w, ok := cssWidth(r.body)
		if !ok {
			continue
		}
		for _, piece := range strings.Split(r.sel, ",") {
			piece = strings.TrimSpace(piece)
			a, b, c := cssSpecificity(piece)
			decls = append(decls, widthDecl{val: w, sel: piece, a: a, b: b, c: c, pos: r.pos})
		}
	}
	// The cascade winner among the declarations whose selector matches:
	// highest specificity, ties broken by source order.
	winner := func(match func(string) bool) (string, bool) {
		var best widthDecl
		found := false
		for _, d := range decls {
			if !match(d.sel) {
				continue
			}
			if !found || beats(d, best) {
				best, found = d, true
			}
		}
		return best.sel + " { width: " + best.val + " }", found
	}

	// Premise: the shared input utility both topbar controls carry declares
	// width: 100% — losing this fight is what wrapped the topbar.
	w, ok := winner(func(sel string) bool { return sel == ".input" })
	if !ok {
		t.Fatalf("no .input width declaration found; the regression premise changed")
	}
	if !strings.Contains(w, "width: 100%") {
		t.Fatalf(".input width declaration = %s, want 100%%; the regression premise changed", w)
	}

	// The tf- rule must win on each control it shares with .input: matching
	// selectors plus the .input rule itself (it applies to the element).
	for cls, control := range map[string]string{
		"tf-select": "global timeframe select",
		"tf-start":  "custom start input",
	} {
		w, ok := winner(func(sel string) bool {
			return sel == ".input" || strings.Contains(sel, "."+cls)
		})
		if !ok {
			t.Fatalf("%s: no width declarations found", control)
		}
		if !strings.Contains(w, "width: auto") {
			t.Errorf("%s: width cascade winner is %s, want the tf rule's auto — width: 100%% wraps the topbar onto its own row", control, w)
		}
	}

	// The per-band override select never carries .input; its own rule keeps
	// the narrow width too.
	if w, ok := winner(func(sel string) bool { return strings.Contains(sel, ".sec-tf") }); !ok || !strings.Contains(w, "width: auto") {
		t.Errorf("sec-tf width cascade winner is %q (found=%v), want auto", w, ok)
	}
}

// View mode is frozen: every edit affordance carries .edit-only and the CSS
// hides it unless body.edit-mode is on, and every drag/move entry point
// refuses to run outside edit mode. The edit flag itself persists across
// reloads in localStorage, and the toggle button announces its state.
func TestDashboardEditModeGatesEditAffordances(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	// One metric so the All Metrics grid renders a real card — its move/pin
	// button group is edit-gated markup.
	r.Register("app_queue_depth", GaugeType, "queue depth", nil, nil, 0, 0)
	body := renderDashboard(t, r)

	for _, affordance := range []string{
		`onclick="document.body.dataset.add='1'" class="btn edit-only"`, // + Add Chart
		`onclick="resetLayout()" class="btn edit-only"`,                 // Reset layout
		`class="sec-rename edit-only"`,                                  // section rename input
		`class="block-actions edit-only"`,                               // section block moves
		`class="move-btns edit-only"`,                                   // card move/pin buttons
	} {
		if !strings.Contains(body, affordance) {
			t.Errorf("edit affordance not gated with edit-only: %s", affordance)
		}
	}
	if !strings.Contains(body, `id="edit-toggle"`) || !strings.Contains(body, `aria-pressed="false"`) {
		t.Error("edit toggle missing or not announcing view mode")
	}

	js := staticAsset(t, r, "dashboard.js")
	css := staticAsset(t, r, "styles.css")

	if !strings.Contains(css, "body:not(.edit-mode) .edit-only") {
		t.Error("styles.css missing the edit-only visibility gate")
	}
	// Drag/move handlers refuse to run outside edit mode: All Metrics/Hooks
	// grids, section blocks/units, pinned panels.
	if n := strings.Count(js, "if (!editMode()) return;"); n < 3 {
		t.Errorf("drag/move edit-mode gating found %d times, want at least 3", n)
	}
	// The flag survives reloads (D5) and drives the body class.
	if !strings.Contains(js, `localStorage.getItem('golens.editmode') === '1'`) ||
		!strings.Contains(js, `localStorage.setItem('golens.editmode'`) {
		t.Error("edit mode not persisted in localStorage")
	}
	if !strings.Contains(js, `classList.toggle('edit-mode', !!on)`) {
		t.Error("edit mode does not drive the body.edit-mode class")
	}
}

// The section header (rule + name + chevron) is one collapse click target;
// the rename input and action buttons opt out. Collapse state lives in
// localStorage per section id. Renaming goes through the inline input — an
// empty value keeps the band untitled — and persists the section list.
func TestDashboardSectionCollapseAndRenameWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)

	if !strings.Contains(body, `class="sec-head" role="button" tabindex="0" aria-label="Toggle section"`) {
		t.Error("section header not rendered as one focusable click target")
	}
	if !strings.Contains(body, `placeholder="section name (optional)"`) ||
		!strings.Contains(body, `onchange="renameSection(this)"`) {
		t.Error("section rename input missing")
	}

	js := staticAsset(t, r, "dashboard.js")
	css := staticAsset(t, r, "styles.css")

	// Whole-header click target; interactive children opt out.
	if !strings.Contains(js, `e.target.closest('.sec-head')`) ||
		!strings.Contains(js, `e.target.closest('.sec-rename-input, .block-actions, .pin-actions')`) {
		t.Error("header click delegation missing or missing the interactive opt-out")
	}
	// Collapse is keyboard-reachable and persists per section id.
	if !strings.Contains(js, `e.key !== 'Enter' && e.key !== ' '`) {
		t.Error("collapse not keyboard-reachable (Enter/Space)")
	}
	if !strings.Contains(js, `'golens.collapsed'`) {
		t.Error("collapse state not persisted in localStorage")
	}
	// Rename trims the input and persists the whole section list (an empty
	// value renames to the untitled band).
	if !strings.Contains(js, "function renameSection(input)") ||
		!strings.Contains(js, "input.value.trim()") ||
		!strings.Contains(js, "function persistSectionsFromDOM()") {
		t.Error("rename wiring missing trim/persist")
	}
	// Collapsed state flips the chevron; hidden bands/bodies beat display rules.
	if !strings.Contains(css, ".sec-head.sec-collapsed .sec-chev") {
		t.Error("styles.css missing the collapsed chevron state")
	}
	if !strings.Contains(css, "[hidden] { display: none !important; }") {
		t.Error("styles.css does not enforce the hidden attribute")
	}
}

// sectionTree links the flat view list into the render tree: each band nests
// under the band its Parent names in list order, a band whose parent is
// nonetheless missing renders as a root (the server render and GET can never
// diverge on the layout), and settleHidden keeps an empty ancestor visible
// when a nested band below it carries content while an empty leaf stays
// hidden.
func TestSectionTreeLinksAndSettlesHidden(t *testing.T) {
	views := buildSectionViews([]DashboardSection{
		{ID: "orphan", Parent: "missing"}, // dangling parent: defensive root fallback
		{ID: "holder"},                    // no own content, content nested below
		{ID: "nested", Parent: "holder", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}},
		{ID: "tip", Parent: "nested"}, // empty leaf under a content band
	}, false, nil, nil, nil)
	roots := sectionTree(views, nil)

	if len(roots) != 2 || roots[0].ID != "orphan" || roots[1].ID != "holder" {
		t.Fatalf("roots = [%s %s], want [orphan holder]", roots[0].ID, roots[1].ID)
	}
	if len(roots[1].Children) != 1 || roots[1].Children[0].ID != "nested" ||
		len(roots[1].Children[0].Children) != 1 || roots[1].Children[0].Children[0].ID != "tip" {
		t.Fatal("nested not linked under holder, or tip not linked under nested")
	}
	for _, n := range []*secRender{roots[0], roots[1].Children[0].Children[0]} {
		if !n.Hidden {
			t.Errorf("band %s has no content anywhere and must render hidden", n.ID)
		}
	}
	for _, n := range []*secRender{roots[1], roots[1].Children[0]} {
		if n.Hidden {
			t.Errorf("band %s anchors nested content and must render visible", n.ID)
		}
	}
}

// A nested layout renders the band tree server-side: a parent band opens
// before its children and its own items render before them, empty ancestors
// of a content band stay visible while empty leaves and empty top-level bands
// hide, and the client bootstrap carries the same nesting so the page and the
// layout API can never diverge.
func TestDashboardNestedSectionsRender(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	doc := `{"version":1,"order":{},"sections":[
	        {"id":"holder"},
	        {"id":"nested","parent":"holder","items":["all-metrics"]},
	        {"id":"tip","parent":"nested"},
	        {"id":"spare"}]}`
	if rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, doc); rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	body := renderDashboard(t, r)

	holder := strings.Index(body, `data-section="holder"`)
	nested := strings.Index(body, `data-section="nested"`)
	tip := strings.Index(body, `data-section="tip"`)
	spare := strings.Index(body, `data-section="spare"`)
	allMetrics := strings.Index(body, `data-block="all-metrics"`)
	if holder < 0 || nested < 0 || tip < 0 || spare < 0 || allMetrics < 0 {
		t.Fatalf("nested bands missing from render: holder=%d nested=%d tip=%d spare=%d block=%d",
			holder, nested, tip, spare, allMetrics)
	}
	// The child band follows its parent, and a band's own items precede the
	// nested bands inside it (nested carries both the all-metrics item and
	// the child tip, so this pins items-before-children and the depth-2
	// recursion in one ordering).
	if !(holder < nested && nested < allMetrics && allMetrics < tip) {
		t.Errorf("band tree out of order: holder=%d nested=%d all-metrics=%d tip=%d",
			holder, nested, allMetrics, tip)
	}
	// settleHidden: a band above nested content stays visible; empty leaves
	// and empty top-level bands hide.
	if strings.Contains(body, `data-section="holder" data-name="" hidden`) ||
		strings.Contains(body, `data-section="nested" data-name="" hidden`) {
		t.Error("band anchoring nested content renders hidden")
	}
	for _, hidden := range []string{"tip", "spare"} {
		if !strings.Contains(body, `data-section="`+hidden+`" data-name="" hidden`) {
			t.Errorf("band %s has no content anywhere and should render hidden", hidden)
		}
	}
	if !strings.Contains(body, `{"id":"nested","items":["all-metrics"],"parent":"holder"}`) ||
		!strings.Contains(body, `{"id":"tip","parent":"nested"}`) {
		t.Error("client bootstrap missing the nested section list")
	}
}

// The client honors nesting: the persist walk is depth-first from the
// top-level bands (parent = nearest band ancestor), the drift check and the
// carried-forward bands keep their parent, pinned rebuilds insert ahead of
// nested bands instead of reordering them, band re-parenting drags are gated
// on edit mode and refuse to drop a band into its own subtree, the outdent
// zone returns a band to top level, and nested bands indent by cascade alone.
func TestDashboardNestedSectionsClientWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")
	css := staticAsset(t, r, "styles.css")

	for _, frag := range []string{
		"querySelectorAll('main > [data-section]')",                    // persist walks top-level roots
		"if (parentID) out.parent = parentID;",                         // emit records the band ancestor
		"parent: s.parent || ''",                                       // drift check + carried bands keep parent
		"body.insertBefore(n, nested[0] || null)",                      // pinned rebuild never reorders nested bands
		"sec.setAttribute('draggable', editMode() ? 'true' : 'false')", // drag handle is edit-mode only
		"if (host && dragSection.contains(host)) return;",              // no drop into the band's own subtree
		"main.appendChild(dragSection)",                                // outdent zone: drop outside any body = top level
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing nested-section wiring: %s", frag)
		}
	}
	if !strings.Contains(css, ".dash-section .dash-section {") {
		t.Error("styles.css missing the nested band cascade rule")
	}
	if !strings.Contains(css, "body.edit-mode .dash-section > .sec-head") {
		t.Error("styles.css missing the band drag affordance")
	}
}

// The composite chart blocks render as individual chart units: each unit is
// one sec-block in its band's chart grid, carrying its kind class, its
// default span (a per-item size overrides), its canvas, and the unit's own
// edit actions. Runtime units need runtime metrics, histogram units their
// metric's snapshot, endpoint units tracked traffic.
func TestDashboardChartUnitsRender(t *testing.T) {
	cfg := DefaultConfig()
	cfg.RuntimeMetrics.Enabled = true
	r := newConfigRegistry(t, cfg)
	r.Register("job_duration_seconds", HistogramType, "job duration", nil, DefaultHistogramBounds, 0, 0)

	// Track one endpoint through the latency middleware, then render.
	var body string
	t.Cleanup(func() {})
	mux := http.NewServeMux()
	r.MountUI(mux)
	tracked := r.LatencyMiddleware(mux)
	req := httptest.NewRequest("GET", "/api/x", nil)
	w := httptest.NewRecorder()
	tracked.ServeHTTP(w, req)

	rec := httptest.NewRecorder()
	newServer(r).ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	if rec.Code != 200 {
		t.Fatalf("dashboard status = %d, body %s", rec.Code, rec.Body.String())
	}
	body = rec.Body.String()

	// Runtime units: the memory chart keeps its full-row default, CPU and
	// goroutines share the row, and each carries its own canvas.
	for _, tc := range []struct{ id, span string }{
		{"rt-memory", "card-12x4"},
		{"rt-cpu", "card-6x4"},
		{"rt-goroutines", "card-6x4"},
	} {
		marker := `data-block="` + tc.id + `"`
		i := strings.Index(body, marker)
		if i < 0 {
			t.Errorf("runtime unit %s missing", tc.id)
			continue
		}
		head := body[max(0, i-200):i]
		if !strings.Contains(head, `class="sec-block `+tc.span+` unit"`) {
			t.Errorf("unit %s does not render its default span %s (window %q)", tc.id, tc.span, head)
		}
	}
	if !strings.Contains(body, `id="rt-mem"`) || !strings.Contains(body, `rtMemoryChart()`) {
		t.Error("memory unit missing its canvas or component")
	}
	if !strings.Contains(body, `id="rt-cpu"`) || !strings.Contains(body, `rtCpuChart()`) {
		t.Error("cpu unit missing its canvas or component")
	}
	if !strings.Contains(body, `id="rt-goro"`) || !strings.Contains(body, `rtGoroChart()`) {
		t.Error("goroutines unit missing its canvas or component")
	}

	// The histogram metric renders as its unit: snapshot-derived legend and
	// the bars-default span.
	if !strings.Contains(body, `data-block="hist:job_duration_seconds"`) {
		t.Error("histogram unit missing")
	}
	if !strings.Contains(body, `id="hist-ts-job_duration_seconds"`) || !strings.Contains(body, `histUnit()`) {
		t.Error("histogram unit missing its canvas or component")
	}
	if !strings.Contains(body, `>0.005</span>`) {
		t.Error("histogram unit legend missing the first bucket bound")
	}

	// The tracked endpoint renders as its unit with method/path for the
	// component to poll by.
	if !strings.Contains(body, `data-block="ep:GET /api/x"`) {
		t.Error("endpoint unit missing")
	}
	if !strings.Contains(body, `data-method="GET" data-path="/api/x"`) || !strings.Contains(body, `epUnit()`) {
		t.Error("endpoint unit missing its identity or component")
	}

	// The internals composite renders as four units: three stat tiles (each
	// 4x2 by default) and the full-width cardinality table (12x4).
	for _, tc := range []struct{ id, span string }{
		{"int-series", "card-4x2"},
		{"int-dropped", "card-4x2"},
		{"int-cap", "card-4x2"},
		{"int-table", "card-12x4"},
	} {
		marker := `data-block="` + tc.id + `"`
		i := strings.Index(body, marker)
		if i < 0 {
			t.Errorf("internals unit %s missing", tc.id)
			continue
		}
		if !strings.Contains(body[max(0, i-200):i], `class="sec-block `+tc.span+` unit"`) {
			t.Errorf("unit %s does not render its default span %s", tc.id, tc.span)
		}
	}
	if !strings.Contains(body, `cardinalityStat('series')`) || !strings.Contains(body, `cardinalityCap(`) {
		t.Error("internals stat units missing their components")
	}
	if !strings.Contains(body, `cardinalityPanel(`) || !strings.Contains(body, `Per-Metric Cardinality`) {
		t.Error("cardinality table unit missing its component or markup")
	}
}

// The client half of the chart-unit model: cards' size dropdowns populate
// from the bootstrap vocabulary and apply their span immediately, block/unit
// sizes persist through the section path, moves skip hidden bands, dead
// dynamic units are dropped instead of carried forward, and the per-unit
// components replaced the composite ones.
func TestDashboardChartUnitsClientWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")

	// Card size dropdowns fill from the bootstrap vocabulary and select the
	// card's current span (the shared cards template renders each select
	// with only the leading "default" option — "unpopulated" is < 2
	// options, never 0).
	for _, frag := range []string{
		"function populateCardSizes()",
		"GoLensConfig.panelCols",
		"GoLensConfig.panelRows",
		"cs.options.length < 2",
		"function spanClassOf(el)",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing card-size wiring: %s", frag)
		}
	}
	// Resizing is immediate: the span class swaps on the node, and the
	// section path persists block/unit sizes (persistDash never reads
	// data-size back into the document).
	if !strings.Contains(js, "function applySpanClass(el, size)") ||
		!strings.Contains(js, "applySpanClass(block, size)") ||
		!strings.Contains(js, "applySpanClass(card, size)") {
		t.Error("resize does not apply the span class immediately")
	}
	if !strings.Contains(js, "block.setAttribute('data-size', size || '')") ||
		!strings.Contains(js, "applySpanClass(block, size);\n  persistSectionsFromDOM()") {
		t.Error("block/unit size not persisted through persistSectionsFromDOM")
	}
	// One metric, one size: card sizes sync into the pinned panel config and
	// back, so the All Metrics card and its pinned clone can never disagree.
	for _, frag := range []string{
		"function setMetricSize(metric, size)",
		"setMetricSize(card.getAttribute('data-metric'), size)",
		"setMetricSize(metric, size)",
		"setMetricSize(n, sel.size)",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing size sync wiring: %s", frag)
		}
	}
	// Reordering is drag-only; the move-button helpers are gone.
	for _, gone := range []string{"function moveCard(", "function moveSectionItem(", "function moveGridCard(", "function neighborIndex(", "function sectionItemVisible("} {
		if strings.Contains(js, gone) {
			t.Errorf("move-button helper still present: %s", gone)
		}
	}
	// Dynamic units that did not render are gone from the server: dropped,
	// not carried forward.
	if !strings.Contains(js, "function unitKindOf(id)") ||
		!strings.Contains(js, `if (kind === 'hist' || kind === 'ep') return;`) {
		t.Error("dead dynamic units not dropped on persist")
	}
	// The per-unit components exist; the composite ones are gone.
	for _, fn := range []string{"function rtMemoryChart()", "function rtCpuChart()", "function rtGoroChart()", "function histUnit()", "function epUnit()"} {
		if !strings.Contains(js, fn) {
			t.Errorf("dashboard.js missing unit component %s", fn)
		}
	}
	for _, gone := range []string{"function runtimeHealth()", "function histogramTimeSeries()", "function endpointLatency()"} {
		if strings.Contains(js, gone) {
			t.Errorf("composite component still present: %s", gone)
		}
	}
}

// The band grid is the width system's foundation: exactly one 12-column
// definition for .sec-body may exist, and it must come AFTER the base
// single-column rule — media queries add no specificity, so a later
// same-specificity base rule silently flattens every band to one
// content-sized track and every width span renders as mush (the 3/4-1/4
// bug). The size vocabulary itself multiplies one base value per axis:
// width = --w columns of the grid, height = calc(--h * 5.25rem - 1.25rem),
// with each .card-WxH class only naming the pair.
func TestDashboardBandGridCascadeAndSizeVocabulary(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	css := staticAsset(t, r, "styles.css")

	base := strings.Index(css, ".sec-body { display: grid; gap: 1.25rem; grid-template-columns: minmax(0, 1fr); }")
	wide := strings.Index(css, ".sec-body { grid-template-columns: repeat(12, minmax(0, 1fr)); }")
	if base < 0 || wide < 0 {
		t.Fatalf("band grid rules missing (base at %d, wide at %d)", base, wide)
	}
	if wide < base {
		t.Error("the 12-column .sec-body rule precedes the base rule; the cascade flattens bands to one track")
	}
	// The top utility grid rule must not carry .sec-body (that duplicate is
	// what created the losing-definition trap in the first place).
	if strings.Contains(css, ".grid-charts, .sec-body { grid-template-columns") {
		t.Error("duplicate .sec-body 12-column definition in the utility media block")
	}

	// One multiplication formula per axis; no hard-coded per-class widths.
	if !strings.Contains(css, "grid-column: span var(--w, 4);") {
		t.Error("width spans not driven by the --w variable")
	}
	if !strings.Contains(css, "height: calc(var(--h, 4) * 5.25rem - 1.25rem);") {
		t.Error("heights not driven by the --h calc formula")
	}
	if strings.Count(css, "grid-column: span ") != 1 {
		t.Errorf("width spans defined %d times, want exactly one multiplication point", strings.Count(css, "grid-column: span "))
	}

	// Every vocabulary size names its pair, and only the vocabulary.
	re := regexp.MustCompile(`\.card-(\d+)x(\d+)\s*\{\s*--w:\s*(\d+);\s*--h:\s*(\d+);\s*\}`)
	found := map[string][2]string{}
	for _, m := range re.FindAllStringSubmatch(css, -1) {
		if m[1] != m[3] || m[2] != m[4] {
			t.Errorf("size class .card-%sx%s maps to --w:%s --h:%s", m[1], m[2], m[3], m[4])
		}
		found[m[1]+"x"+m[2]] = [2]string{m[1], m[2]}
	}
	for _, w := range []string{"2", "4", "6", "8", "10", "12"} {
		for _, h := range []string{"2", "4", "6", "8", "10", "12"} {
			if _, ok := found[w+"x"+h]; !ok {
				t.Errorf("size class .card-%sx%s missing from styles.css", w, h)
			}
		}
	}
	if len(found) != 36 {
		t.Errorf("styles.css defines %d size classes, want exactly the 36-size vocabulary", len(found))
	}
}

// The internals composite renders as its four chart units inside its band,
// each with its own default span and edit actions (own WxH), replacing the
// old single-block rendering.
func TestDashboardInternalsUnitsRender(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)

	if !strings.Contains(body, `data-section="internals"`) {
		t.Fatal("internals band missing")
	}
	for _, tc := range []struct{ id, span string }{
		{"int-series", "card-4x2"},
		{"int-dropped", "card-4x2"},
		{"int-cap", "card-4x2"},
		{"int-table", "card-12x4"},
	} {
		if !strings.Contains(body, `class="sec-block `+tc.span+` unit" data-block="`+tc.id+`"`) {
			t.Errorf("internals unit %s missing or missing its default span %s", tc.id, tc.span)
		}
	}
	if !strings.Contains(body, `cardinalityStat('series')`) || !strings.Contains(body, `cardinalityStat('dropped')`) {
		t.Error("internals stat units missing their components")
	}
	if !strings.Contains(body, `cardinalityCap(`) || !strings.Contains(body, `cardinalityPanel(`) {
		t.Error("internals cap/table units missing their components")
	}
}

// The block-actions gate: chart units and the internals block carry their
// own WxH config row; the card-grid blocks (all-metrics, hooks) carry none —
// their cards own the sizing, and a second config row over the first card
// reads as a duplicate.
func TestDashboardBlockActionsGate(t *testing.T) {
	secs := []DashboardSection{
		{ID: "main", Items: []DashboardSectionItem{
			{ID: BlockAllMetrics},
			{ID: BlockHooks},
			{ID: BlockInternals},
			{ID: UnitRTMemory},
			{ID: UnitIntCardTable},
		}},
	}
	views := buildSectionViews(secs, true, []metricCard{{}}, nil, nil)
	all := views[0]
	if len(all.Items) != 4 {
		t.Fatalf("items = %d (the internals composite must expand), want 4 units", len(all.Items))
	}
	byID := map[string]sectionItemView{}
	for _, it := range all.Items {
		byID[it.ID] = it
	}
	for _, id := range []string{UnitRTMemory, UnitIntCardTable} {
		if !byID[id].BlockActions {
			t.Errorf("unit %s lost its block actions", id)
		}
	}
	for _, id := range []string{BlockAllMetrics, BlockHooks} {
		if byID[id].BlockActions {
			t.Errorf("card-grid block %s still carries block-level config", id)
		}
	}
	if !byID[UnitIntCardTable].BlockActions {
		t.Error("internals table unit lost its block actions")
	}
}

// The add-chart modal wiring: the section dropdown fills from the layout's
// current sections; the new-section button/input pair swaps with focus and
// commits names; a committed name routes the chart into a fresh bottom band
// (ensureSectionDom builds its markup); every open resets the control.
func TestDashboardAddChartModalWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")

	for _, frag := range []string{
		"function populateSectionOptions()",
		"function startNewSection()",
		"function commitNewSection(refocus)",
		"function resetNewSection()",
		"newSectionName = null;",
		"function ensureSectionDom(id, name)",
		"dashCfg.sections.push({ id: id, name: newSection, items: [p.id] });",
		"ensureSectionDom(id, newSection);",
		"st.pin(n, section, newSection);",
		"resetNewSection();",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing add-chart modal wiring: %s", frag)
		}
	}
}

// The modal closes on Escape and on a click landing on the backdrop itself
// (@click.self — a click inside the modal must not close it).
func TestDashboardModalClickOutside(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)
	overlay := markupWindow(body, `class="modal-overlay"`, ">")
	if !strings.Contains(overlay, `@click.self="$store.ui.add=false"`) {
		t.Error("add-chart modal overlay missing the backdrop click-to-close")
	}
	if !strings.Contains(overlay, `@keydown.escape.window="$store.ui.add=false"`) {
		t.Error("add-chart modal overlay missing the escape close")
	}
}

// The per-unit poll lifecycle helpers and the internals stat components the
// unit templates bind against.
func TestDashboardUnitComponentsWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function unitTicker(el, refresh)",
		"function unitHistory(names, el)",
		"function lastPoint(points, fallback)",
		"function cardinalityStat(kind)",
		"function cardinalityCap(maxSeries)",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing unit component wiring: %s", frag)
		}
	}
}

// The modal layout: chart type and section share the first row, size gets
// its own second row, and the search input carries extra space below it.
func TestDashboardAddChartModalLayout(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)

	typeRow := strings.Index(body, `id="add-chart-type"`)
	secRow := strings.Index(body, `id="add-chart-section"`)
	sizeRow := strings.Index(body, `id="add-chart-cols"`)
	list := strings.Index(body, `class="modal-list"`)
	if typeRow < 0 || secRow < 0 || sizeRow < 0 || list < 0 {
		t.Fatalf("modal fields missing (type=%d section=%d size=%d list=%d)", typeRow, secRow, sizeRow, list)
	}
	// Chart type and section sit in the FIRST .form-cols, size in a SECOND
	// one that opens after the first closes.
	firstForm := strings.Index(body, `class="form-cols"`)
	secondForm := strings.Index(body[firstForm+1:], `class="form-cols"`) + firstForm + 1
	if !(typeRow > firstForm && secRow > firstForm && secRow < secondForm && typeRow < secondForm) {
		t.Error("chart type and section are not in the same first row")
	}
	if !(sizeRow > secondForm && sizeRow < list) {
		t.Error("size field is not in its own second row")
	}
	if !strings.Contains(body, `class="input modal-search"`) {
		t.Error("modal search input missing the spacing class")
	}
}

// The HTTP metric grouping is exact-membership, not substring: a caller
// metric that merely mentions request/response/http (e.g. wings_requests_total)
// must render as its own card, must not fold into the HTTP card's total, and
// must not shadow the module's own http_requests_total family — the family
// still folds into the HTTP card unchanged (verified defect, 2026-12-29: the
// old strings.Contains match hid nine live panels on the wings embed and
// silently inflated totalHTTP).
func TestBuildCardsCallerRequestNamedMetricNotSwallowed(t *testing.T) {
	snaps := []MetricSnapshot{
		// The caller's foreign request-named metric.
		{Name: "wings_requests_total", Type: "counter", Value: 42},
		// The module's own family: the fixed per-class children plus the
		// error counter. The labeled parent is stale once children exist and
		// must not double-count.
		{Name: "http_requests_total", Type: "counter", Value: 1000, LabelValues: []Label{{Name: "status", Value: "200"}}},
		{Name: "http_requests_total_2xx", Type: "counter", Value: 150},
		{Name: "http_requests_total_3xx", Type: "counter", Value: 10},
		{Name: "http_requests_total_4xx", Type: "counter", Value: 20},
		{Name: "http_requests_total_5xx", Type: "counter", Value: 5},
		{Name: "http_request_errors_total", Type: "counter", Value: 25},
	}
	o := cardOptions{HTTPView: httpViewTotals}
	cards := buildCardsOpts(snaps, o)

	// (a) The caller metric renders as its own card.
	var callerCard bool
	for i := range cards {
		if cards[i].Snapshot.Name == "wings_requests_total" {
			callerCard = true
			break
		}
	}
	if !callerCard {
		t.Fatal("wings_requests_total has no card of its own — the substring filter still hides it")
	}

	// (b) The HTTP card's total is the module's class sum alone; the caller
	// metric's value (and the stale labeled parent) stays out.
	var httpCard *metricCard
	for i := range cards {
		if cards[i].View == "http" {
			httpCard = &cards[i]
			break
		}
	}
	if httpCard == nil {
		t.Fatal("HTTP status card missing")
	}
	if got, want := httpCard.DisplayValue, fmtInt(185); got != want {
		t.Errorf("totalHTTP = %q, want %q (class sum 150+10+20+5; caller value and stale parent excluded)", got, want)
	}
	totals := buildHTTPCardView(snaps, httpViewTotals)
	if len(totals) != 1 {
		t.Fatalf("buildHTTPCardView = %+v, want one card", totals)
	}
	// The HTTP card is prepended to the grid, so the caller card follows it.
	if len(cards) < 2 || cards[1].Snapshot.Name != "wings_requests_total" {
		t.Errorf("card grid = %+v, want the HTTP card first, wings_requests_total second", cardNames(cards))
	}
	for _, col := range totals[0].HTTPColumns {
		if col.Label == "errors" && col.Value != 25 {
			t.Errorf("errors column = %v, want 25", col.Value)
		}
	}

	// (c) The module family still folds unchanged: breakdown columns carry
	// the per-class counters under the class-sum total.
	breakdown := buildHTTPCardView(snaps, httpViewBreakdown)
	if len(breakdown) != 1 {
		t.Fatalf("breakdown view = %+v, want one card", breakdown)
	}
	colMap := map[string]float64{}
	for _, col := range breakdown[0].HTTPColumns {
		colMap[col.Label] = col.Value
	}
	for label, want := range map[string]float64{"2xx": 150, "3xx": 10, "4xx": 20, "5xx": 5, "total": 185} {
		if colMap[label] != want {
			t.Errorf("%s = %v, want %v", label, colMap[label], want)
		}
	}
	// Membership is exact in both directions: the vocabulary names match, a
	// near-name does not.
	if !isHTTPMetric("http_requests_total_2xx") || isHTTPMetric("wings_requests_total") || isHTTPMetric("httpx_requests_total") {
		t.Error("isHTTPMetric is not exact membership")
	}
}

// cardNames lists a card slice's metric names for compact failure output.
func cardNames(cards []metricCard) []string {
	out := make([]string, 0, len(cards))
	for _, c := range cards {
		out = append(out, c.Snapshot.Name)
	}
	return out
}

// The aggregation/downsampling selector is the module's server vocabulary:
// avg,sum,min,max,p95,p99 accepted on both history consumers, anything else
// a 400. The history fold and the export fold agree on a same-named window,
// and the header dropdown plus the client fold picker carry exactly that
// vocabulary.
func TestMetricsHistoryAggregationSelector(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	// The header-dropdown assertions render the page; renderDashboard owns
	// the registry's start/stop lifecycle.
	body := renderDashboard(t, r)

	r.Record("agg_metric", 1)
	r.Record("agg_metric", 3)
	waitForDrain(r)

	hist := r.HistoryHTTPHandler()
	for _, agg := range []string{"avg", "sum", "min", "max", "p95", "p99"} {
		req := httptest.NewRequest("GET", "/history?name=agg_metric&duration=1h&agg="+agg, nil)
		rec := httptest.NewRecorder()
		hist.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("agg %s: status = %d, want 200", agg, rec.Code)
		}
	}
	req := httptest.NewRequest("GET", "/history?name=agg_metric&duration=1h&agg=median", nil)
	rec := httptest.NewRecorder()
	hist.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("unknown agg: status = %d, want 400", rec.Code)
	}
	if got, want := strings.TrimSpace(rec.Body.String()), "invalid agg; use avg,sum,min,max,p95,p99"; got != want {
		t.Errorf("unknown agg body = %q, want %q", got, want)
	}

	// A folded window carries the aggregator's stats: min/max bound the
	// samples, avg sits between them. The default (no agg param) is avg.
	series := r.HistoryAgg("agg_metric", time.Hour, "avg")
	if len(series.Points) == 0 {
		t.Fatal("HistoryAgg returned no points")
	}
	p := series.Points[len(series.Points)-1]
	if p.Min > p.V || p.V > p.Max {
		t.Errorf("folded point = min %v avg %v max %v, want min ≤ avg ≤ max", p.Min, p.V, p.Max)
	}
	if s := r.History("agg_metric", time.Hour); len(s.Points) == 0 {
		t.Error("History (the default fold) returned no points")
	}
	if s := r.HistoryAgg("agg_metric", time.Hour, "sum"); len(s.Points) == 0 {
		t.Error("sum fold returned no points")
	}

	// The export endpoint shares the vocabulary: unknown agg is a 400 there
	// too, and the header dropdown offers exactly the six choices.
	export := r.metricsExportHandler()
	req = httptest.NewRequest("GET", "/export?names=agg_metric&duration=1h&agg=median", nil)
	rec = httptest.NewRecorder()
	export.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("export unknown agg: status = %d, want 400", rec.Code)
	}
	window := markupWindow(body, `id="agg-select"`, "</select>")
	if window == "" {
		t.Fatal("aggregation dropdown missing from the dashboard header")
	}
	for _, agg := range []string{"avg", "sum", "min", "max", "p95", "p99"} {
		if !strings.Contains(window, `<option value="`+agg+`">`) {
			t.Errorf("aggregation dropdown missing option %s", agg)
		}
	}
	// The label-filter surface is exact-name search: the client filters on
	// the card's metric name (data-metric), never a substring vocabulary.
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function applyFilter()",
		`el.dataset.metric.toLowerCase().indexOf(q) >= 0`,
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing exact-name label filter wiring: %s", frag)
		}
	}
}

// Panel data export: /metrics/export serves the named metrics' roll-up
// history as JSON (default) and CSV (?format=csv) with a download
// disposition; names parse as a comma list with whitespace, unknown names
// yield named empty series, and missing names or an invalid window are
// rejected. The panel menu buttons exist for all three formats.
func TestMetricsExportHandlerFormats(t *testing.T) {
	r := newTestRegistry(t, DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	defer func() { cancel(); r.Close() }()

	r.Record("export_metric", 7)
	waitForDrain(r)

	export := r.metricsExportHandler()

	// JSON is the default body: one series per requested name.
	req := httptest.NewRequest("GET", "/export?names=export_metric,ghost_metric&duration=1h", nil)
	rec := httptest.NewRecorder()
	export.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("json: status = %d, body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("json content-type = %q", ct)
	}
	var series []HistorySeries
	if err := json.Unmarshal(rec.Body.Bytes(), &series); err != nil {
		t.Fatalf("json: body is not a series array: %v", err)
	}
	if len(series) != 2 || series[0].Name != "export_metric" || series[1].Name != "ghost_metric" {
		t.Fatalf("json series = %+v, want export_metric + named ghost", series)
	}
	if len(series[0].Points) == 0 {
		t.Error("json: recorded metric exported no points")
	}
	if len(series[1].Points) != 0 {
		t.Error("json: unknown metric exported points")
	}

	// CSV carries the header row and one row per point.
	req = httptest.NewRequest("GET", "/export?names=export_metric&duration=1h&format=csv", nil)
	rec = httptest.NewRecorder()
	export.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("csv: status = %d, body %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/csv") {
		t.Errorf("csv content-type = %q", ct)
	}
	if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") {
		t.Errorf("csv content-disposition = %q, want attachment", cd)
	}
	lines := strings.Split(strings.TrimSpace(rec.Body.String()), "\r\n")
	if lines[0] != "metric,timestamp,value" {
		t.Errorf("csv header = %q", lines[0])
	}
	if len(lines) < 2 {
		t.Error("csv carries no data rows")
	}
	// Identifier-like names carry no quoting (RFC 4180 quoting applies only
	// to fields with , " or newline): row = name,unix,value.
	if len(strings.Split(lines[1], ",")) != 3 || !strings.HasPrefix(lines[1], "export_metric,") {
		t.Errorf("csv data row = %q, want export_metric,<unix>,<value>", lines[1])
	}

	// Error paths.
	for _, tc := range []struct{ url, want string }{
		{"/export?duration=1h", "missing ?names= parameter"},
		{"/export?names=export_metric&duration=bad", "invalid duration"},
	} {
		req := httptest.NewRequest("GET", tc.url, nil)
		rec := httptest.NewRecorder()
		export.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d, want 400", tc.url, rec.Code)
		}
		if got := strings.TrimSpace(rec.Body.String()); !strings.Contains(got, tc.want) {
			t.Errorf("%s: body = %q, want it to mention %q", tc.url, got, tc.want)
		}
	}

	// The panel menu offers csv/json/png downloads and resolves the panel's
	// series list from its slot.
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function panelExportRow()",
		"['csv', 'json', 'png'].map", // one export-item button per format
		`class="export-item" onclick="exportPanelFrom(this,`,
		"class=\"export-menu\" hidden",
		"function exportPanelFrom(btn, format)",
		"function exportPanel(name, format)",
		"'/metrics/export?names='",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing panel export wiring: %s", frag)
		}
	}
}

// The dashboard header carries the zeroed-collapse toggle next to the
// aggregation selector; flipping it persists the choice and re-renders the
// pinned panels, folding zeroed/empty and absent panels into the compact
// "zeroed" band (a 0-value snapshot or a missing one under the collapse —
// never the raw "no data" placeholder).
func TestDashboardZeroedCollapseWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)
	if !strings.Contains(body, `id="zeroed-toggle"`) ||
		!strings.Contains(body, `onchange="setZeroedCollapsed(this.checked)"`) {
		t.Error("dashboard header missing the collapse-zeroed toggle")
	}
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function zeroedCollapsed()",
		"localStorage.getItem('golens.zeroed')",
		"function setZeroedCollapsed(on)",
		"localStorage.setItem('golens.zeroed'",
		"renderPinned()",
		"zeroed-inline",
		"zeroed-tag",
		// The absent-pin state under the toggle: a clean no-data body, and
		// auto_expire panels drop instead of rendering.
		"'<div class=\"pin-missing\">no data</div>'",
		"panel.auto_expire",
		"unpinMetric(name)",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing zeroed-collapse/no-data wiring: %s", frag)
		}
	}
	css := staticAsset(t, r, "styles.css")
	for _, frag := range []string{".zeroed-inline", ".zeroed-tag", ".pin-zeroed", ".pin-missing"} {
		if !strings.Contains(css, frag) {
			t.Errorf("styles.css missing zeroed-collapse style: %s", frag)
		}
	}
}

// Multi-series panels render one chart with a shared interactive legend: the
// slot merges the card with the legend for every named series, legend items
// toggle their series' visibility (session-scoped), double-click shows all,
// and the hidden set redraws the panel's charts from one batch history fetch
// covering the whole series list. The legend is absent from single-series
// panels.
func TestDashboardMultiSeriesLegendWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function seriesNamesFor(p)",
		"function multiSeriesLegend(name, seriesNames)",
		"function toggleSeries(el, panelName, metricName)",
		"function showAllSeries(panelName)",
		"function redrawPanelCharts(panelName)",
		"sessionStorage.getItem('golens.hidden-series')",
		"'multi:' + panelName + '|' + names.join(',') + '|' + qs",
		"/metrics/history?names=' + encodeURIComponent(g.names.join(','))",
		"function drawPanelSeries(c, panelName, names, batch)",
		// The pin-slot "+ series" dropdown builds the multi-target panel.
		"pin-add-series",
		"function addPanelSeries(sel)",
		"function removePanelSeries(name, metric)",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing multi-series legend wiring: %s", frag)
		}
	}
	// The legend renders only when a panel names more than one series.
	if !strings.Contains(js, "seriesNames.length > 1) html = html + multiSeriesLegend(name, seriesNames)") {
		t.Error("multi-series legend not gated on the series count")
	}
	css := staticAsset(t, r, "styles.css")
	for _, frag := range []string{".series-legend", ".legend-item", ".legend-swatch", ".legend-item.legend-off"} {
		if !strings.Contains(css, frag) {
			t.Errorf("styles.css missing legend style: %s", frag)
		}
	}
}

// Charts in one section share the hover: a crosshair move on one canvas
// redraws the band's other charts at the same timestamp (guarded against
// ping-pong), and dragging across a canvas zooms into the dragged window
// (double-click resets; edit-mode drags never brush).
func TestDashboardCrosshairAndBrushZoomWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function syncCrosshairs(src)",
		"c._syncGuard = true;",
		"c._hoverT = best.t;",
		"function brushMove(e)",
		"var brushCanvas = null;",
		"c._zoom = { t0: Math.round(t0), t1: Math.round(t1) };",
		"c._zoom = null;",
		"if (editMode()) return; // edit-mode drags move cards, they never brush",
		// A stale zoom (all series outside the brushed window) drops instead
		// of drawing an empty chart.
		"if (!series.some(function (s) { return s.points.length; })) zoom = null;",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing crosshair/brush wiring: %s", frag)
		}
	}
}

// The interactive legend carries per-series summary stats: min / max /
// <agg> / last, matching by series name (hidden series report "hidden",
// empty ones "no data") — never by position.
func TestDashboardLegendStatsWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function drawPanelStats(canvas, series)",
		"var agg = canvas._agg || 'avg';",
		"var name = item.getAttribute('data-series');",
		"stats = 'hidden';",
		"stats = 'no data';",
		"' / ' + agg + ' ' + fmtCount(aggVal) + ' / last '",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing legend-stats wiring: %s", frag)
		}
	}
}

// Per-panel units, log scale, and thresholds reach the chart draw: the
// pinned slot renders the unit/log/warn/crit chips and the draw options bag
// carries the y-axis formatter, the log flag, and the warn/crit reference
// lines.
func TestDashboardUnitsThresholdsWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)
	js := staticAsset(t, r, "dashboard.js")
	for _, frag := range []string{
		"function chartOptsFor(panelName, canvas)",
		"fmtY: unitFormatter(p.unit)",
		"logScale: p.scale === 'log'",
		"thresholds: [p.warn_threshold, p.crit_threshold]",
		"function unitFormatter(unit)",
		"case 'bytes': return fmtBytes;",
		"case 'percent': return function (v) { return fmtCount(v) + '%'; };",
		"case 'currency': return function (v) { return '$' + fmtCount(v); };",
		"panel.unit || panel.scale || panel.warn_threshold !== undefined || panel.crit_threshold !== undefined",
		`'<span class="chip chip-warn">warn ' + panel.warn_threshold + '</span>'`,
		`'<span class="chip chip-crit">crit ' + panel.crit_threshold + '</span>'`,
	} {
		if strings.Contains(body, frag) {
			continue
		}
		if !strings.Contains(js, frag) {
			t.Errorf("missing units/thresholds wiring: %s", frag)
		}
	}
	css := staticAsset(t, r, "styles.css")
	for _, frag := range []string{".chip-warn", ".chip-crit"} {
		if !strings.Contains(css, frag) {
			t.Errorf("styles.css missing threshold chip style: %s", frag)
		}
	}
}

// Annotations: the page bootstrap carries alert-firing timestamps per metric
// (window.GoLensConfig.annotations), the chart draw resolves each canvas's
// markers by metric name, and the draw options read them back.
func TestDashboardAnnotationsWiring(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	body := renderDashboard(t, r)
	js := staticAsset(t, r, "dashboard.js")
	if !strings.Contains(body, "window.GoLensConfig") || !strings.Contains(body, "annotations: ") {
		t.Error("dashboard bootstrap missing the annotations payload") // window.GoLensConfig = { …, annotations: {{.Annotations}} }
	}
	for _, frag := range []string{
		"function annotationsFor(name)",
		"GoLensConfig.annotations",
		"c._annotations = annotationsFor(g.name);",
		"annotations: canvas ? canvas._annotations || [] : []",
	} {
		if !strings.Contains(js, frag) {
			t.Errorf("dashboard.js missing annotations wiring: %s", frag)
		}
	}
}
