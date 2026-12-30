package golens

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newConfigRegistry(t *testing.T, cfg Config) *Registry {
	t.Helper()
	cfg.UI.Enabled = true
	return newTestRegistry(t, cfg)
}

func configRequest(handler http.HandlerFunc, method, body string) *httptest.ResponseRecorder {
	var reader *bytes.Reader
	if body == "" {
		reader = bytes.NewReader(nil)
	} else {
		reader = bytes.NewReader([]byte(body))
	}
	req := httptest.NewRequest(method, "/metrics/config", reader)
	rec := httptest.NewRecorder()
	handler(rec, req)
	return rec
}

func decodeConfig(t *testing.T, rec *httptest.ResponseRecorder) DashboardConfig {
	t.Helper()
	var d DashboardConfig
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		t.Fatalf("unmarshal %q: %v", rec.Body.String(), err)
	}
	return d
}

// GET with no saved document serves the defaults: version 1 with empty —
// not null — panels and order arrays.
func TestDashboardConfigDefaults(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	rec := configRequest(r.dashboardConfigHandler(), http.MethodGet, "")
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Errorf("content-type = %q", ct)
	}
	d := decodeConfig(t, rec)
	if d.Version != 1 {
		t.Errorf("version = %d, want 1", d.Version)
	}
	if d.Panels == nil || len(d.Panels) != 0 {
		t.Errorf("panels = %+v, want empty non-nil", d.Panels)
	}
	if d.Order.AllMetrics == nil || d.Order.Hooks == nil || d.Order.Endpoints == nil {
		t.Errorf("order arrays must be non-nil, got %+v", d.Order)
	}
}

// PUT saves the document and GET serves it back. Sizes are normalized at
// the edge: a legacy preset in the PUT body is stored and echoed as the
// width×height span it renders as, so the saved document only ever carries
// the canonical vocabulary.
func TestDashboardConfigPutGetRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"panels":[{"id":"p1","metric":"queue_depth","chart_type":"line","size":"lg"}],
	         "order":{"all_metrics":["queue_depth"],"hooks":[],"endpoints":[]},
	         "http_card_view":"totals"}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	saved := decodeConfig(t, rec)
	if len(saved.Panels) != 1 || saved.Panels[0].Metric != "queue_depth" ||
		saved.Panels[0].ChartType != "line" || saved.Panels[0].Size != "12x4" {
		t.Errorf("echoed panels = %+v", saved.Panels)
	}
	if saved.Order.AllMetrics[0] != "queue_depth" {
		t.Errorf("echoed order = %+v", saved.Order)
	}
	if saved.HTTPCardView != "totals" {
		t.Errorf("http_card_view = %q, want totals", saved.HTTPCardView)
	}

	rec = configRequest(h, http.MethodGet, "")
	if got := decodeConfig(t, rec); len(got.Panels) != 1 || got.Panels[0].Metric != "queue_depth" ||
		got.Panels[0].Size != "12x4" {
		t.Errorf("GET after PUT = %+v", got)
	}
}

// Invalid documents are rejected with a 400 whose body is itself valid JSON
// (clients parsing r.json() must never hit invalid JSON on failure paths).
func TestDashboardConfigPutValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"malformed json", `{"version":1,`},
		{"wrong version", `{"version":2}`},
		{"missing panel id", `{"version":1,"panels":[{"metric":"m"}]}`},
		{"missing panel metric", `{"version":1,"panels":[{"id":"p1"}]}`},
		{"bad chart type", `{"version":1,"panels":[{"id":"p1","metric":"m","chart_type":"pyramid"}]}`},
		{"bad size", `{"version":1,"panels":[{"id":"p1","metric":"m","size":"xxl"}]}`},
		{"bad http card view", `{"version":1,"http_card_view":"mega"}`},
		{"bad timeframe", `{"version":1,"timeframe":"2h"}`},
		{"bad section timeframe", `{"version":1,"sections":[{"id":"a","timeframe":"fortnight"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newConfigRegistry(t, DefaultConfig())
			rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400", rec.Code)
			}
			var e map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
				t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
			}
			if e["error"] == "" {
				t.Error("error body missing error message")
			}
		})
	}
}

// gridSize is the single size vocabulary shared by the PUT validator and the
// loader: canonical width×height spans pass through, the legacy single-axis
// presets map onto the spans the old size classes rendered, the empty size
// stays empty, and everything else is rejected so the loader can fall back
// to the default cell.
func TestGridSizeMapsSpansAndLegacyPresets(t *testing.T) {
	tests := []struct {
		in  string
		out string
		ok  bool
	}{
		{"", "", true},
		{"8x4", "8x4", true},   // canonical spans pass through
		{"4x2", "4x2", true},   // smallest span
		{"12x6", "12x6", true}, // largest span
		{"sm", "4x4", true},
		{"md", "8x4", true},
		{"lg", "12x4", true},
		{"xxl", "", false},   // legacy test's unknown value
		{"13x2", "", false},  // width outside the 12-column grid
		{"8x8", "8x8", true}, // both axes in the expanded 2..12 vocabulary
		{"8X4", "", false},   // uppercase separator is not vocabulary
		{"8", "", false},     // height missing
		{"x4", "", false},    // width missing
	}
	for _, tc := range tests {
		out, ok := gridSize(tc.in)
		if out != tc.out || ok != tc.ok {
			t.Errorf("gridSize(%q) = %q,%v; want %q,%v", tc.in, out, ok, tc.out, tc.ok)
		}
	}
}

// PUT accepts the legacy sm/md/lg presets and stores their width×height
// mappings, so every saved document carries the canonical vocabulary and
// legacy names are read-only (a rollback to an older golens still reads its
// own files).
func TestDashboardConfigPutNormalizesPanelSizes(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	doc := `{"version":1,"panels":[
		{"id":"p1","metric":"m1","size":"sm"},
		{"id":"p2","metric":"m2","size":"md"},
		{"id":"p3","metric":"m3","size":"lg"},
		{"id":"p4","metric":"m4","size":"6x2"}]}`
	rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	want := map[string]string{"m1": "4x4", "m2": "8x4", "m3": "12x4", "m4": "6x2"}
	saved := decodeConfig(t, rec)
	if len(saved.Panels) != len(want) {
		t.Fatalf("echoed %d panels, want %d", len(saved.Panels), len(want))
	}
	for _, p := range saved.Panels {
		if p.Size != want[p.Metric] {
			t.Errorf("panel %s size = %q, want %q", p.Metric, p.Size, want[p.Metric])
		}
	}
}

// The panel count is capped by MaxMetrics.
func TestDashboardConfigPutPanelCap(t *testing.T) {
	cfg := DefaultConfig()
	cfg.MaxMetrics = 2
	r := newConfigRegistry(t, cfg)
	doc := `{"version":1,"panels":[
		{"id":"p1","metric":"m1"},{"id":"p2","metric":"m2"},{"id":"p3","metric":"m3"}]}`
	rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, doc)
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", rec.Code)
	}
}

// Unknown methods are rejected; DELETE resets to defaults.
func TestDashboardConfigDeleteResets(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	rec := configRequest(h, http.MethodPatch, `{}`)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("PATCH status = %d, want 405", rec.Code)
	}

	rec = configRequest(h, http.MethodPut, `{"version":1,"panels":[{"id":"p1","metric":"m"}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d", rec.Code)
	}

	rec = configRequest(h, http.MethodDelete, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", rec.Code)
	}
	if d := decodeConfig(t, configRequest(h, http.MethodGet, "")); len(d.Panels) != 0 {
		t.Errorf("panels after reset = %+v, want none", d.Panels)
	}
}

// A configured dashboard_config path persists the document across Registry
// instances.
func TestDashboardConfigPersistsAcrossRegistries(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dash.json")

	cfg := DefaultConfig()
	cfg.UI.DashboardConfig = path
	r := newConfigRegistry(t, cfg)
	doc := `{"version":1,"panels":[{"id":"p1","metric":"m","chart_type":"gauge"}],"order":{}}`
	if rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, doc); rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("document not persisted: %v", err)
	}
	r.Close()

	r2 := newConfigRegistry(t, cfg)
	defer r2.Close()
	d := decodeConfig(t, configRequest(r2.dashboardConfigHandler(), http.MethodGet, ""))
	if len(d.Panels) != 1 || d.Panels[0].Metric != "m" || d.Panels[0].ChartType != "gauge" {
		t.Errorf("reloaded config = %+v, want saved panel", d)
	}
}

// A corrupt or wrong-version file on disk must never crash startup: the
// registry falls back to defaults.
func TestDashboardConfigCorruptFileFallsBack(t *testing.T) {
	tests := []struct {
		name    string
		content string
	}{
		{"garbage", "not json at all"},
		{"wrong version", `{"version":99,"panels":[]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "dash.json")
			if err := os.WriteFile(path, []byte(tc.content), 0o644); err != nil {
				t.Fatal(err)
			}
			cfg := DefaultConfig()
			cfg.UI.DashboardConfig = path
			r := newConfigRegistry(t, cfg)
			defer r.Close()
			d := decodeConfig(t, configRequest(r.dashboardConfigHandler(), http.MethodGet, ""))
			if d.Version != 1 || len(d.Panels) != 0 {
				t.Errorf("loaded = %+v, want defaults", d)
			}
		})
	}
}

// Persist-first: when the document cannot be written, the PUT fails and GET
// keeps serving the last successfully saved document.
func TestDashboardConfigPutPersistFailureKeepsLastDoc(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	// A directory as the file path makes the persist write fail.
	cfg.UI.DashboardConfig = filepath.Join(dir, "dash.json")
	if err := os.MkdirAll(cfg.UI.DashboardConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	r := newConfigRegistry(t, cfg)
	h := r.dashboardConfigHandler()

	rec := configRequest(h, http.MethodPut, `{"version":1,"panels":[]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", rec.Code)
	}

	rec = configRequest(h, http.MethodPut, `{"version":1,"panels":[{"id":"p1","metric":"m"}]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("second PUT status = %d, want 500", rec.Code)
	}
	if d := decodeConfig(t, configRequest(h, http.MethodGet, "")); len(d.Panels) != 0 {
		t.Errorf("memory mutated despite failed persist: %+v", d)
	}
}

// The persist temp file never outlives the PUT: a failed rename (target path
// is a directory) and the happy path both leave no <path>.tmp behind.
func TestDashboardConfigPersistLeavesNoTempFile(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	// A directory as the file path makes the temp write succeed but the
	// rename onto the target fail.
	cfg.UI.DashboardConfig = filepath.Join(dir, "dash.json")
	if err := os.MkdirAll(cfg.UI.DashboardConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	h := newConfigRegistry(t, cfg).dashboardConfigHandler()
	tmp := cfg.UI.DashboardConfig + ".tmp"

	rec := configRequest(h, http.MethodPut, `{"version":1,"panels":[{"id":"p1","metric":"m"}]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("PUT status = %d, want 500 (rename onto a directory fails)", rec.Code)
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("failed rename left %s behind", tmp)
	}

	// Happy path: the rename consumes the temp file; nothing lingers.
	if err := os.Remove(cfg.UI.DashboardConfig); err != nil {
		t.Fatal(err)
	}
	rec = configRequest(h, http.MethodPut, `{"version":1,"panels":[{"id":"p1","metric":"m"}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(tmp); !os.IsNotExist(err) {
		t.Errorf("successful persist left %s behind", tmp)
	}
}

// A PUT persist failure whose error text contains double quotes (the
// configured path itself does) must still yield a valid JSON error body
// through writeJSONError — string interpolation would emit unparseable JSON.
// DELETE is covered separately: it removes the file instead of persisting,
// so its failure modes differ (see TestDashboardConfigDeleteFailureQuotedErrorBody).
func TestDashboardConfigPersistFailureQuotedErrorBody(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	// A missing parent directory fails the temp write, and the quote in the
	// file name surfaces in the os error text.
	cfg.UI.DashboardConfig = filepath.Join(dir, "missing", `da"sh.json`)
	h := newConfigRegistry(t, cfg).dashboardConfigHandler()

	rec := configRequest(h, http.MethodPut, `{"version":1,"panels":[]}`)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body %s", rec.Code, rec.Body.String())
	}
	var e map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
	}
	if !strings.Contains(e["error"], `da"sh.json`) {
		t.Errorf("error = %q, want the quoted path to survive intact", e["error"])
	}
}

// The saved document drives the card builders: a panel's chart_type and size
// override the per-kind default, an unhonorable saved chart falls back to the
// default view, and the HTTP card view selects the column set. Builders only
// ever see the canonical width×height vocabulary — the PUT and the loader
// normalize sizes before a document is served (TestDashboardConfigPutGetRoundTrip).
func TestCardOptionsHonorDashboardConfig(t *testing.T) {
	o := cardOptions{
		HTTPView: "totals",
		panels: map[string]DashboardPanel{
			"m_line":     {ID: "1", Metric: "m_line", ChartType: "line", Size: "12x4"},
			"m_nobars":   {ID: "2", Metric: "m_nobars", ChartType: "bars"},
			"queue_hist": {ID: "3", Metric: "queue_hist"},
		},
	}
	snaps := []MetricSnapshot{
		{Name: "m_line", Type: "counter", Value: 1},
		{Name: "m_nobars", Type: "counter", Value: 2},
		{Name: "queue_hist", Type: "histogram", Count: 5, Buckets: []BucketSnapshot{{UpperBound: 1, Count: 5}}},
		{Name: "http_requests_total_2xx", Type: "counter", Value: 9},
	}
	cards := buildCardsOpts(snaps, o)

	byName := map[string]metricCard{}
	for _, c := range cards {
		byName[c.Snapshot.Name] = c
	}
	if c := byName["m_line"]; c.View != "line" || c.Size != "12x4" {
		t.Errorf("m_line view/size = %q/%q, want line/12x4", c.View, c.Size)
	}
	// A saved bars chart on a bucket-less counter cannot be honored: number
	// fallback instead of an empty chart.
	if c := byName["m_nobars"]; c.View != "number" {
		t.Errorf("m_nobars view = %q, want number fallback", c.View)
	}
	// Histograms default to the widened span their bar rows need.
	if c := byName["queue_hist"]; c.View != "bars" || c.Size != "8x4" {
		t.Errorf("queue_hist view/size = %q/%q, want bars/8x4", c.View, c.Size)
	}
	// The HTTP card leads the grid with the configured view and the
	// full-row span.
	if cards[0].Snapshot.Name != "http_requests_total" || cards[0].HTTPView != "totals" {
		t.Errorf("http card = %+v, want totals view", cards[0].Snapshot)
	}
	if cards[0].Size != "12x4" {
		t.Errorf("http card size = %q, want the full-row 12x4 span", cards[0].Size)
	}
}

// --- sections -------------------------------------------------------------------

func getDashboardConfig(t *testing.T, r *Registry) DashboardConfig {
	t.Helper()
	return decodeConfig(t, configRequest(r.dashboardConfigHandler(), http.MethodGet, ""))
}

func sectionIDs(d DashboardConfig) []string {
	ids := make([]string, 0, len(d.Sections))
	for _, s := range d.Sections {
		ids = append(ids, s.ID)
	}
	return ids
}

func itemIDs(items []DashboardSectionItem) []string {
	ids := make([]string, 0, len(items))
	for i := range items {
		ids = append(ids, items[i].ID)
	}
	return ids
}

func defaultSectionIDs() []string {
	def := defaultDashboardSections()
	ids := make([]string, 0, len(def))
	for _, s := range def {
		ids = append(ids, s.ID)
	}
	return ids
}

func sameStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// The PUT validator enforces the section contract: section ids required and
// unique; items non-empty strings; each well-known block id placed at most
// once across all sections; non-block items must reference an existing
// panel, at most once per band (copies across bands are legal — see
// TestDashboardConfigPutPanelCopiesRoundTrip); panel ids may never collide
// with a reserved block id (they would be ambiguous in Items). Parent
// pointers must name an existing section, never the section itself, and
// never form a cycle — the server's recursive band render halts on exactly
// that.
func TestDashboardConfigPutSectionValidation(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"empty section id", `{"version":1,"sections":[{"id":"","items":[]}]}`},
		{"duplicate section id", `{"version":1,"sections":[{"id":"a"},{"id":"a"}]}`},
		{"block in two sections", `{"version":1,"sections":[{"id":"a","items":["hooks"]},{"id":"b","items":["hooks"]}]}`},
		{"unknown panel ref", `{"version":1,"sections":[{"id":"a","items":["no_such_panel"]}]}`},
		{"panel twice in one section", `{"version":1,"panels":[{"id":"p1","metric":"m"}],"sections":[{"id":"a","items":["p1","p1"]}]}`},
		{"empty item", `{"version":1,"sections":[{"id":"a","items":[""]}]}`},
		{"panel id reserved block id", `{"version":1,"panels":[{"id":"hooks","metric":"webhook_calls"}]}`},
		{"self parent", `{"version":1,"sections":[{"id":"a","parent":"a"}]}`},
		{"unknown parent", `{"version":1,"sections":[{"id":"a","parent":"ghost"}]}`},
		{"two-section parent cycle", `{"version":1,"sections":[{"id":"a","parent":"b"},{"id":"b","parent":"a"}]}`},
		{"three-section parent cycle", `{"version":1,"sections":[{"id":"a","parent":"b"},{"id":"b","parent":"c"},{"id":"c","parent":"a"}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newConfigRegistry(t, DefaultConfig())
			rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body %s", rec.Code, rec.Body.String())
			}
			var e map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
				t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
			}
			if e["error"] == "" {
				t.Error("error body missing error message")
			}
		})
	}
}

// Valid section documents save and read back: names are optional (empty =
// untitled band), items may be empty, and items may mix well-known blocks
// with pinned panel ids.
func TestDashboardConfigPutSectionsRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"panels":[{"id":"p1","metric":"my_metric"}],"order":{},
	        "sections":[{"id":"main","items":["all-metrics","p1"]},{"id":"spare","items":[]}]}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	saved := decodeConfig(t, rec)
	if len(saved.Sections) != 2 {
		t.Fatalf("echoed sections = %+v, want 2", saved.Sections)
	}
	if saved.Sections[0].ID != "main" || saved.Sections[0].Name != "" ||
		saved.Sections[0].Items[0].ID != "all-metrics" || saved.Sections[0].Items[1].ID != "p1" {
		t.Errorf("section main = %+v", saved.Sections[0])
	}
	if saved.Sections[1].ID != "spare" || len(saved.Sections[1].Items) != 0 {
		t.Errorf("section spare = %+v, want empty items", saved.Sections[1])
	}

	// A saved document's sections win over any seeding on every later GET.
	got := getDashboardConfig(t, r)
	if !sameStrings(sectionIDs(got), []string{"main", "spare"}) {
		t.Errorf("GET sections = %v, want [main spare]", sectionIDs(got))
	}
}

// The same panel may be placed once per band — each band renders its own
// copy of the chart — while a band showing it twice stays a 400 (see
// TestDashboardConfigPutSectionValidation). Copies survive the round trip:
// the layout client re-PUTs the whole document on every edit, so a dropped
// placement would silently un-copy a chart.
func TestDashboardConfigPutPanelCopiesRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"panels":[{"id":"p1","metric":"my_metric"}],"order":{},
	        "sections":[{"id":"main","items":["p1"]},{"id":"spare","items":["p1"]}]}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	saved := decodeConfig(t, rec)
	if len(saved.Sections) != 2 ||
		!sameStrings(itemIDs(saved.Sections[0].Items), []string{"p1"}) ||
		!sameStrings(itemIDs(saved.Sections[1].Items), []string{"p1"}) {
		t.Fatalf("echoed sections = %+v, want p1 in both bands", saved.Sections)
	}

	got := getDashboardConfig(t, r)
	for _, s := range got.Sections {
		if !sameStrings(itemIDs(s.Items), []string{"p1"}) {
			t.Errorf("GET section %s items = %v, want [p1]", s.ID, s.Items)
		}
	}
}

// The dashboard-global timeframe and per-band overrides persist like the rest
// of the document: every accepted vocabulary value (relative preset, custom)
// round-trips PUT → GET, and a document omitting the fields clears them.
func TestDashboardConfigTimeframeRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"timeframe":"4h","order":{},"sections":[` +
		`{"id":"main","items":["all-metrics"],"timeframe":"5m"},` +
		`{"id":"spare","items":[],"timeframe":"custom"}]}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	saved := decodeConfig(t, rec)
	if saved.Timeframe != "4h" {
		t.Errorf("echoed timeframe = %q, want 4h", saved.Timeframe)
	}
	if len(saved.Sections) != 2 || saved.Sections[0].Timeframe != "5m" || saved.Sections[1].Timeframe != "custom" {
		t.Errorf("echoed section timeframes = %+v", saved.Sections)
	}

	got := getDashboardConfig(t, r)
	if got.Timeframe != "4h" || len(got.Sections) != 2 ||
		got.Sections[0].Timeframe != "5m" || got.Sections[1].Timeframe != "custom" {
		t.Errorf("GET after PUT = %+v", got)
	}

	// PUT replaces the whole document, so omitted timeframes clear again.
	rec = configRequest(h, http.MethodPut, `{"version":1,"order":{},"sections":[{"id":"main","items":["all-metrics"]}]}`)
	if rec.Code != 200 {
		t.Fatalf("second PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if got := getDashboardConfig(t, r); got.Timeframe != "" || got.Sections[0].Timeframe != "" {
		t.Errorf("omitted timeframes must clear: %+v", got)
	}
}

// A hand-edited document carries no validation guarantee: unsupported
// timeframe values — global and per-band — are healed to "follow global" on
// load, in memory; the file on disk stays untouched, matching the
// broken-parent heal. An unhealed value would 400 every history fetch under
// it and brick layout persistence once the band is PUT back.
func TestDashboardConfigHealsTimeframesOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dash.json")
	authored := `{"version":1,"timeframe":"2h","order":{},"sections":[` +
		`{"id":"a","items":[],"timeframe":"fortnight"},` +
		`{"id":"b","items":[],"timeframe":"5m"}]}`
	if err := os.WriteFile(path, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.UI.DashboardConfig = path
	r := newConfigRegistry(t, cfg)
	defer r.Close()

	got := getDashboardConfig(t, r)
	if got.Timeframe != "" {
		t.Errorf("global timeframe = %q, want healed to empty", got.Timeframe)
	}
	byID := map[string]DashboardSection{}
	for _, s := range got.Sections {
		byID[s.ID] = s
	}
	if byID["a"].Timeframe != "" {
		t.Errorf("section a timeframe = %q, want healed to empty", byID["a"].Timeframe)
	}
	if byID["b"].Timeframe != "5m" {
		t.Errorf("section b timeframe = %q, want kept", byID["b"].Timeframe)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != authored {
		t.Errorf("healing rewrote %s on disk", path)
	}
}

// Panel sizes heal on load exactly like timeframes: documents saved before
// the grid system carry legacy presets (mapped onto their spans) or junk
// (default cell), and an unhealed value must not survive into the served
// document — the client renders span classes straight from it. Healing is
// in-memory only; the file keeps the authored names so an older golens can
// still read them.
func TestDashboardConfigHealsPanelSizesOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dash.json")
	authored := `{"version":1,"panels":[
		{"id":"p1","metric":"m1","size":"md"},
		{"id":"p2","metric":"m2","size":"6x6"},
		{"id":"p3","metric":"m3","size":"bogus"}],"order":{},"sections":[]}`
	if err := os.WriteFile(path, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.UI.DashboardConfig = path
	r := newConfigRegistry(t, cfg)
	defer r.Close()

	got := getDashboardConfig(t, r)
	want := map[string]string{"m1": "8x4", "m2": "6x6", "m3": ""}
	if len(got.Panels) != len(want) {
		t.Fatalf("GET panels = %+v, want %d", got.Panels, len(want))
	}
	for _, p := range got.Panels {
		if p.Size != want[p.Metric] {
			t.Errorf("panel %s size = %q, want %q", p.Metric, p.Size, want[p.Metric])
		}
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != authored {
		t.Errorf("healing rewrote %s on disk", path)
	}
}

// Presets reach the layout through neither the loader heal nor the PUT
// validator, so seeding heals them too: an invalid band timeframe must not
// survive into the served document, and healing must not mutate the caller's
// preset slice, which may alias shared config state.
func TestDashboardSectionsSeedHealsTimeframes(t *testing.T) {
	t.Run("go preset", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		r.PresetDashboardSections(
			DashboardSection{ID: "a", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}, Timeframe: "fortnight"},
			DashboardSection{ID: "b", Items: []DashboardSectionItem{{ID: BlockInternals}}, Timeframe: "5m"},
		)
		byID := map[string]DashboardSection{}
		for _, s := range getDashboardConfig(t, r).Sections {
			byID[s.ID] = s
		}
		if byID["a"].Timeframe != "" {
			t.Errorf("go preset timeframe = %q, want healed to empty", byID["a"].Timeframe)
		}
		if byID["b"].Timeframe != "5m" {
			t.Errorf("valid preset timeframe = %q, want kept", byID["b"].Timeframe)
		}
	})
	t.Run("yaml preset", func(t *testing.T) {
		yamlPreset := []DashboardSection{{ID: "y", Items: []DashboardSectionItem{{ID: BlockInternals}}, Timeframe: "fortnight"}}
		cfg := DefaultConfig()
		cfg.UI.DashboardSections = yamlPreset
		r := newConfigRegistry(t, cfg)
		if secs := getDashboardConfig(t, r).Sections; len(secs) != 1 || secs[0].Timeframe != "" {
			t.Errorf("yaml preset sections = %+v, want the invalid timeframe healed to empty", secs)
		}
		if yamlPreset[0].Timeframe != "fortnight" {
			t.Errorf("healing mutated the caller's preset: %+v", yamlPreset)
		}
	})
}

// Seed priority while no document has been saved: Go preset > YAML fallback >
// built-in default. An invalid preset is skipped whole (never half-applied)
// and falls through to the next surface.
func TestDashboardSectionsSeedPriority(t *testing.T) {
	goPreset := []DashboardSection{{ID: "from-go", Name: "Go", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}}}
	yamlPreset := []DashboardSection{{ID: "from-yaml", Name: "YAML", Items: []DashboardSectionItem{{ID: BlockInternals}}}}
	dupPreset := []DashboardSection{{ID: "x"}, {ID: "x"}}

	t.Run("go preset", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		r.PresetDashboardSections(goPreset...)
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"from-go"}) {
			t.Errorf("sections = %v, want [from-go]", ids)
		}
	})
	t.Run("yaml fallback", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.UI.DashboardSections = yamlPreset
		r := newConfigRegistry(t, cfg)
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"from-yaml"}) {
			t.Errorf("sections = %v, want [from-yaml]", ids)
		}
	})
	t.Run("go wins over yaml", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.UI.DashboardSections = yamlPreset
		r := newConfigRegistry(t, cfg)
		r.PresetDashboardSections(goPreset...)
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"from-go"}) {
			t.Errorf("sections = %v, want [from-go]", ids)
		}
	})
	t.Run("default layout", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, defaultSectionIDs()) {
			t.Errorf("sections = %v, want default %v", ids, defaultSectionIDs())
		}
	})
	t.Run("invalid go preset skipped", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		r.PresetDashboardSections(dupPreset...)
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, defaultSectionIDs()) {
			t.Errorf("sections = %v, want default %v after an invalid preset", ids, defaultSectionIDs())
		}
	})
	t.Run("invalid yaml skipped", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.UI.DashboardSections = dupPreset
		r := newConfigRegistry(t, cfg)
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, defaultSectionIDs()) {
			t.Errorf("sections = %v, want default %v after an invalid yaml preset", ids, defaultSectionIDs())
		}
	})
}

// Seed-once: presets shape the layout only while no document has been saved.
// A PUT's document then wins on every GET, and DELETE drops it so the preset
// seeds again.
func TestDashboardSectionsSeedOnce(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	r.PresetDashboardSections(DashboardSection{ID: "preset", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}})
	h := r.dashboardConfigHandler()

	if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"preset"}) {
		t.Fatalf("preset did not seed the unsaved layout: %v", ids)
	}

	rec := configRequest(h, http.MethodPut, `{"version":1,"order":{},"sections":[{"id":"saved","items":["internals"]}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"saved"}) {
		t.Errorf("saved document must win over the preset: %v", ids)
	}

	if rec := configRequest(h, http.MethodDelete, ""); rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", rec.Code)
	}
	if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, []string{"preset"}) {
		t.Errorf("preset must re-seed after DELETE: %v", ids)
	}
}

// Pre-sections v1 documents keep working unchanged: they load, keep their
// panels, and render the built-in default layout — both loaded from disk and
// saved via a PUT that omits sections.
func TestDashboardSectionsBackCompat(t *testing.T) {
	t.Run("saved document without sections", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "dash.json")
		if err := os.WriteFile(path, []byte(`{"version":1,"panels":[{"id":"p1","metric":"m","chart_type":"gauge"}],"order":{}}`), 0o644); err != nil {
			t.Fatal(err)
		}
		cfg := DefaultConfig()
		cfg.UI.DashboardConfig = path
		r := newConfigRegistry(t, cfg)
		d := getDashboardConfig(t, r)
		if len(d.Panels) != 1 || d.Panels[0].Metric != "m" {
			t.Errorf("panels = %+v, want the saved panel", d.Panels)
		}
		if ids := sectionIDs(d); !sameStrings(ids, defaultSectionIDs()) {
			t.Errorf("sections = %v, want default %v", ids, defaultSectionIDs())
		}
	})
	t.Run("put without sections", func(t *testing.T) {
		r := newConfigRegistry(t, DefaultConfig())
		rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, `{"version":1,"order":{}}`)
		if rec.Code != 200 {
			t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
		}
		if saved := decodeConfig(t, rec); saved.Sections != nil {
			t.Errorf("sections = %+v, want nil (omitted sections normalize off)", saved.Sections)
		}
		if ids := sectionIDs(getDashboardConfig(t, r)); !sameStrings(ids, defaultSectionIDs()) {
			t.Errorf("sections = %v, want default %v", ids, defaultSectionIDs())
		}
	})
}

// Nested sections save and read back with their parent pointers intact, and a
// parent may be defined later in the list than its children — the flat list
// is order-free for parent resolution.
func TestDashboardConfigPutSectionsNestedRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"order":{},"sections":[
	        {"id":"inner","parent":"outer","items":["internals"]},
	        {"id":"outer","items":["all-metrics"]}]}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if saved := decodeConfig(t, rec); saved.Sections[0].ID != "inner" || saved.Sections[0].Parent != "outer" {
		t.Errorf("echoed sections = %+v, want inner nested under outer", saved.Sections)
	}

	byID := map[string]DashboardSection{}
	for _, s := range getDashboardConfig(t, r).Sections {
		byID[s.ID] = s
	}
	if byID["inner"].Parent != "outer" || byID["outer"].Parent != "" {
		t.Errorf("GET parents = inner:%q outer:%q, want inner:outer outer:\"\"", byID["inner"].Parent, byID["outer"].Parent)
	}
}

// A hand-edited document on disk with broken parent pointers loads healed:
// dangling, self, and cyclic parents are promoted to top level while a valid
// nest survives — in memory only, so the file keeps its authored bytes and a
// later PUT re-persists the healed layout. One warning line names every
// healed section.
func TestDashboardConfigHealsBrokenParentsOnLoad(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dash.json")
	authored := `{"version":1,"order":{},"sections":[` +
		`{"id":"outer","items":["all-metrics"]},` +
		`{"id":"inner","parent":"outer","items":["internals"]},` +
		`{"id":"dangling","parent":"ghost"},` +
		`{"id":"selfie","parent":"selfie"},` +
		`{"id":"ca","parent":"cb"},{"id":"cb","parent":"ca"}]}`
	if err := os.WriteFile(path, []byte(authored), 0o644); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	redirectLog(t, &logs)
	cfg := DefaultConfig()
	cfg.UI.DashboardConfig = path
	r := newConfigRegistry(t, cfg)
	defer r.Close()

	byID := map[string]DashboardSection{}
	for _, s := range getDashboardConfig(t, r).Sections {
		byID[s.ID] = s
	}
	for _, id := range []string{"dangling", "selfie"} {
		if byID[id].Parent != "" {
			t.Errorf("%s parent = %q, want cleared to top level", id, byID[id].Parent)
		}
	}
	// A cycle is broken at its first list-order member; the other member
	// keeps its parent pointer and stays nested under the promoted band (the
	// heal keeps each band's own children), so the graph is acyclic again.
	if byID["ca"].Parent != "" {
		t.Errorf("ca parent = %q, want the cycle broken at the first list-order member", byID["ca"].Parent)
	}
	if byID["cb"].Parent != "ca" {
		t.Errorf("cb parent = %q, want kept as a child of the promoted band", byID["cb"].Parent)
	}
	if byID["inner"].Parent != "outer" {
		t.Errorf("inner parent = %q, want the valid nest preserved", byID["inner"].Parent)
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != authored {
		t.Errorf("healing rewrote %s on disk", path)
	}
	if !strings.Contains(logs.String(), "broken parents promoted to top level: dangling, selfie, ca") {
		t.Errorf("healing warning missing: %s", logs.String())
	}
}

// DELETE's contract is "no saved document": the file is removed, not
// overwritten with defaults, so presets re-seed after a reset (seed-once).
// Resetting with nothing on disk is still a successful, idempotent reset.
func TestDashboardConfigDeleteRemovesSavedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dash.json")
	cfg := DefaultConfig()
	cfg.UI.DashboardConfig = path
	h := newConfigRegistry(t, cfg).dashboardConfigHandler()

	rec := configRequest(h, http.MethodPut, `{"version":1,"panels":[{"id":"p1","metric":"m"}]}`)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("document not persisted: %v", err)
	}

	rec = configRequest(h, http.MethodDelete, "")
	if rec.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, want 204", rec.Code)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("DELETE left %s on disk", path)
	}

	rec = configRequest(h, http.MethodDelete, "")
	if rec.Code != http.StatusNoContent {
		t.Errorf("second DELETE status = %d, want 204 (idempotent)", rec.Code)
	}
}

// A DELETE that cannot remove the document (the path is a non-empty
// directory) fails with a valid JSON error body through writeJSONError —
// string interpolation would emit unparseable JSON. A missing file is not a
// failure: it is the "no saved document" state DELETE is meant to reach.
func TestDashboardConfigDeleteFailureQuotedErrorBody(t *testing.T) {
	dir := t.TempDir()
	cfg := DefaultConfig()
	// A non-empty directory as the path makes os.Remove fail with an error
	// that is not ENOENT, and the quote in the name surfaces in its text.
	cfg.UI.DashboardConfig = filepath.Join(dir, `da"shdir`)
	if err := os.MkdirAll(cfg.UI.DashboardConfig, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.UI.DashboardConfig, "occupied"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	h := newConfigRegistry(t, cfg).dashboardConfigHandler()

	rec := configRequest(h, http.MethodDelete, "")
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500, body %s", rec.Code, rec.Body.String())
	}
	var e map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
		t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
	}
	if !strings.Contains(e["error"], `da"shdir`) {
		t.Errorf("error = %q, want the quoted path to survive intact", e["error"])
	}
}

// The legacy chart composites expand into their individual chart units on
// read/render: runtime-health becomes the three runtime units in order,
// idempotently (an already-expanded list passes through unchanged).
func TestExpandSectionsMigratesComposites(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	secs := []DashboardSection{
		{ID: BlockRuntimeHealth, Name: "Runtime Health", Items: []DashboardSectionItem{{ID: BlockRuntimeHealth}}},
		{ID: "main", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}},
	}
	out := r.expandSections(secs, false)
	if out[0].ID != BlockRuntimeHealth {
		t.Fatalf("band id changed: %s", out[0].ID)
	}
	got := make([]string, 0, len(out[0].Items))
	for _, it := range out[0].Items {
		got = append(got, it.ID)
	}
	if !sameStrings(got, runtimeUnitIDs) {
		t.Errorf("expanded items = %v, want %v", got, runtimeUnitIDs)
	}
	// The untouched band stays untouched.
	if len(out[1].Items) != 1 || out[1].Items[0].ID != BlockAllMetrics {
		t.Errorf("plain block item altered: %+v", out[1].Items)
	}
	// Idempotent: expanding an expanded list changes nothing.
	again := r.expandSections(out, false)
	if fmt.Sprint(again) != fmt.Sprint(out) {
		t.Errorf("expansion not idempotent:\nfirst  %v\nsecond %v", out, again)
	}
}

// A unit that exists on the server but is placed nowhere (a histogram metric
// registered after the layout was saved) joins the end of the last band that
// already shows a unit of its family — a new chart is never invisible. A
// family placed nowhere is left alone: deliberate removal stays removed.
func TestExpandSectionsAppendsMissingUnitsToFamilyBand(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig()) // registers one histogram metric
	r.Register("job_duration_seconds", HistogramType, "job duration", nil, DefaultHistogramBounds, 0, 0)

	// Family present: the new histogram unit appends to the histogram band.
	secs := []DashboardSection{
		{ID: "hist", Items: []DashboardSectionItem{{ID: UnitHistPrefix + "http_request_duration_seconds"}}},
		{ID: "main", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}},
	}
	out := r.expandSections(secs, true)
	items := out[0].Items
	if len(items) != 2 || items[1].ID != UnitHistPrefix+"job_duration_seconds" {
		t.Errorf("missing unit not appended to the family band: %+v", items)
	}
	if len(out[1].Items) != 1 {
		t.Errorf("unit leaked into another band: %+v", out[1].Items)
	}

	// Family placed nowhere: nothing appends even though units exist.
	secs = []DashboardSection{{ID: "main", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}}}
	out = r.expandSections(secs, true)
	if len(out[0].Items) != 1 {
		t.Errorf("familyless layout grew items: %+v", out[0].Items)
	}
}

// Chart units obey the block uniqueness rule: one placement tree-wide. A
// unit repeated across bands is a rejected PUT (a rejected PUT retries
// forever on the client, so the gate must be airtight).
func TestDashboardConfigPutRejectsDuplicateUnit(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()
	doc := `{"version":1,"order":{},"sections":[
	        {"id":"a","items":["rt-cpu"]},
	        {"id":"b","items":["rt-cpu"]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 400 {
		t.Errorf("duplicate unit PUT status = %d, want 400, body %s", rec.Code, rec.Body.String())
	}
	// Same rule within one band.
	doc = `{"version":1,"order":{},"sections":[{"id":"a","items":["hist:x","hist:x"]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 400 {
		t.Errorf("same-band duplicate unit PUT status = %d, want 400", rec.Code)
	}
}

// Chart units are valid section items on PUT (syntax-checked: non-empty,
// in-vocabulary size), so a migrated client document persists cleanly — but
// a panel may not claim a unit id, which would be ambiguous in Items.
func TestDashboardConfigPutAcceptsUnitsRejectsUnitPanelIDs(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()
	doc := `{"version":1,"order":{},"sections":[
	        {"id":"a","items":[{"id":"ep:GET /api/x","size":"4x4"},{"id":"rt-memory","size":"12x4"}]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 200 {
		t.Errorf("unit items PUT status = %d, want 200, body %s", rec.Code, rec.Body.String())
	}
	// Malformed unit ids are rejected: prefixes must carry content.
	doc = `{"version":1,"order":{},"sections":[{"id":"a","items":["hist:"]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 400 {
		t.Errorf("empty hist unit PUT status = %d, want 400", rec.Code)
	}
	// A panel wearing a unit id is ambiguous and rejected.
	doc = `{"version":1,"panels":[{"id":"rt-cpu","metric":"my_metric"}],"order":{},"sections":[{"id":"a","items":["rt-cpu"]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 400 {
		t.Errorf("unit-id panel PUT status = %d, want 400, body %s", rec.Code, rec.Body.String())
	}
}

// GET projects the expanded unit list, so clients always see — and persist
// back — the layout rendering uses; a legacy document migrates on the first
// layout edit without a server-side rewrite.
func TestDashboardConfigGetProjectsExpandedUnits(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()
	doc := `{"version":1,"order":{},"sections":[
	        {"id":"ops","name":"Ops","items":["internals","runtime-health"]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	got := getDashboardConfig(t, r)
	var ops *DashboardSection
	for i := range got.Sections {
		if got.Sections[i].ID == "ops" {
			ops = &got.Sections[i]
		}
	}
	if ops == nil {
		t.Fatal("ops band missing from GET projection")
	}
	want := []string{UnitIntSeries, UnitIntDropped, UnitIntCap, UnitIntCardTable, UnitRTMemory, UnitRTCPU, UnitRTGoroutines}
	gotIDs := make([]string, 0, len(ops.Items))
	for _, it := range ops.Items {
		gotIDs = append(gotIDs, it.ID)
	}
	if !sameStrings(gotIDs, want) {
		t.Errorf("GET ops items = %v, want %v", gotIDs, want)
	}
}

// One size per chart, honored by every surface that renders it:
// card_sizes drives the HTTP status card (its 12x4 is a default, not a
// constant) and the hook cards, exactly like any other card; a section
// item's size drives its block or chart unit.
func TestCardSizesReachEveryCardSurface(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	r.Register("hook_metric", GaugeType, "hook gauge", nil, nil, 0, 0)
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"card_sizes":{"http_requests_total":"8x4","hook_metric":"6x4"},"order":{},"sections":[{"id":"main","items":[{"id":"rt-memory","size":"10x4"}]}]}`
	if rec := configRequest(h, http.MethodPut, doc); rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	// The HTTP status card renders only once requests were recorded; the
	// registry runs so the sample drains into the snapshot.
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	t.Cleanup(func() { cancel(); r.Close() })
	r.Record("http_requests_total_2xx", 3)
	waitForDrain(r)

	// The All Metrics fragment renders the HTTP card at the saved span.
	rec := httptest.NewRecorder()
	r.MetricsDataHTTPHandler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics/data", nil))
	if w := markupWindow(rec.Body.String(), `data-metric="http_requests_total"`, "card-head"); !strings.Contains(w, "card-8x4") {
		t.Errorf("HTTP card ignores card_sizes (window %q)", w)
	}

	// The hooks fragment renders the hook card at the saved span.
	hrec := httptest.NewRecorder()
	r.HooksHandler(hrec, httptest.NewRequest("GET", "/metrics/hooks", nil))
	if w := markupWindow(hrec.Body.String(), `data-metric="hook_metric"`, "card-head"); !strings.Contains(w, "card-6x4") {
		t.Errorf("hook card ignores card_sizes (window %q)", w)
	}
}

// healGridSpans maps a loaded document's sizes onto the canonical grid
// vocabulary: legacy sm/md/lg read as the spans they rendered, unknown
// values drop (a dead size would render a class no stylesheet knows).
func TestHealGridSpans(t *testing.T) {
	d := defaultDashboardConfig()
	d.Panels = []DashboardPanel{
		{ID: "p1", Metric: "m1", Size: "lg"},    // legacy: 12x4
		{ID: "p2", Metric: "m2", Size: "sm"},    // legacy: 4x4
		{ID: "p3", Metric: "m3", Size: "6x4"},   // canonical: passthrough
		{ID: "p4", Metric: "m4", Size: "bogus"}, // unknown: dropped
	}
	d.CardSizes = map[string]string{"a": "md", "b": "999x9", "c": ""}
	healGridSpans(d)

	want := []string{"12x4", "4x4", "6x4", ""}
	got := make([]string, 0, len(d.Panels))
	for _, p := range d.Panels {
		got = append(got, p.Size)
	}
	if !sameStrings(got, want) {
		t.Errorf("panel sizes = %v, want %v", got, want)
	}
	if d.CardSizes["a"] != "8x4" {
		t.Errorf("card_sizes md = %q, want 8x4", d.CardSizes["a"])
	}
	if _, ok := d.CardSizes["b"]; ok {
		t.Error("invalid card size b survived healing")
	}
}

// Endpoint unit ids round-trip through their "ep:METHOD path" text form;
// malformed ids (no separator) are rejected by the parser.
func TestEndpointUnitIDRoundTrip(t *testing.T) {
	s := EndpointLatencySnapshot{Method: "GET", Path: "/api/widgets/:id"}
	id := epUnitID(s)
	if id != "ep:GET /api/widgets/:id" {
		t.Fatalf("epUnitID = %q", id)
	}
	method, path, ok := parseEPUnitID(id)
	if !ok || method != "GET" || path != "/api/widgets/:id" {
		t.Errorf("parseEPUnitID = %q %q ok=%v", method, path, ok)
	}
	for _, bad := range []string{"ep:", "ep:GET", "ep:GET "} {
		if _, _, ok := parseEPUnitID(bad); ok {
			t.Errorf("parseEPUnitID(%q) accepted a malformed id", bad)
		}
	}
}

// Every fixed-set chart unit has a soft default span inside the size
// vocabulary — an unlisted unit would render with an empty class and no
// grid placement.
func TestUnitDefaultSizesCoverFixedUnits(t *testing.T) {
	for _, id := range append(append([]string{}, runtimeUnitIDs...), internalUnitIDs...) {
		size, ok := unitDefaultSizes[id]
		if !ok {
			t.Errorf("fixed unit %s has no default size", id)
			continue
		}
		if !validPanelSizes[size] {
			t.Errorf("unit %s default size %q is out of vocabulary", id, size)
		}
	}
	for id := range unitDefaultSizes {
		if unitIDKind(id) == "" {
			t.Errorf("unitDefaultSizes entry %q is not a fixed unit id", id)
		}
	}
}

// The saved endpoint order arranges the endpoint units when the legacy
// endpoint-latency composite expands; endpoints the order does not name
// keep their relative order at the end.
func TestSortEndpointsByOrder(t *testing.T) {
	eps := []EndpointLatencySnapshot{
		{Method: "GET", Path: "/a"},
		{Method: "GET", Path: "/b"},
		{Method: "POST", Path: "/c"},
	}
	sorted := sortEndpointsByOrder(eps, []string{"POST /c", "GET /a"})
	var got []string
	for _, s := range sorted {
		got = append(got, s.Method+" "+s.Path)
	}
	if !sameStrings(got, []string{"POST /c", "GET /a", "GET /b"}) {
		t.Errorf("sorted = %v", got)
	}
	// No order at all: snapshots keep their (path-then-method) sort.
	sorted = sortEndpointsByOrder(eps, nil)
	if len(sorted) != 3 || sorted[0].Path != "/a" {
		t.Errorf("nil order changed snapshot order: %v", sorted)
	}
}

// The internals composite expands into its four units in order; the
// internals family participates in append-missing exactly like runtime.
func TestExpandSectionsInternalsComposite(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	secs := []DashboardSection{
		{ID: BlockInternals, Name: "Internals", Items: []DashboardSectionItem{{ID: BlockInternals, Size: "12x8"}}},
		{ID: "main", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}},
	}
	out := r.expandSections(secs, false)
	got := make([]string, 0, len(out[0].Items))
	for _, it := range out[0].Items {
		got = append(got, it.ID)
	}
	if !sameStrings(got, internalUnitIDs) {
		t.Errorf("internals expansion = %v, want %v", got, internalUnitIDs)
	}
	// Idempotent.
	again := r.expandSections(out, false)
	if fmt.Sprint(again) != fmt.Sprint(out) {
		t.Error("internals expansion not idempotent")
	}
	// The internals family joins the internals band like runtime joins its.
	out = r.expandSections(secs, true)
	if len(out[0].Items) != len(internalUnitIDs) {
		t.Errorf("internals band = %+v", out[0].Items)
	}
	// A layout with no internals units anywhere stays unchanged even with
	// appendMissing: deliberate removal stays removed.
	empty := []DashboardSection{{ID: "main", Items: []DashboardSectionItem{{ID: BlockAllMetrics}}}}
	out = r.expandSections(empty, true)
	if len(out[0].Items) != 1 {
		t.Errorf("familyless layout grew internals units: %+v", out[0].Items)
	}
}

// panelMetrics is the multi-series data model: the effective series list is
// Metric (the primary, backward-compatible series) plus Metrics, deduped,
// empties dropped. Old documents carrying only Metric keep working; a
// metrics-only panel (no primary) still yields its full list.
func TestPanelMetricsDedupesSeriesList(t *testing.T) {
	tests := []struct {
		name  string
		panel DashboardPanel
		want  []string
	}{
		{"legacy single metric", DashboardPanel{Metric: "queue_depth"}, []string{"queue_depth"}},
		{"single metric, empty extras", DashboardPanel{Metric: "queue_depth", Metrics: []string{}}, []string{"queue_depth"}},
		{"metrics only", DashboardPanel{Metrics: []string{"a", "b"}}, []string{"a", "b"}},
		{"primary joined by extras", DashboardPanel{Metric: "a", Metrics: []string{"b", "c"}}, []string{"a", "b", "c"}},
		{"extras duplicating the primary dedupe", DashboardPanel{Metric: "a", Metrics: []string{"a", "b"}}, []string{"a", "b"}},
		{"empty extras dropped", DashboardPanel{Metric: "a", Metrics: []string{"", "b"}}, []string{"a", "b"}},
		{"invalid empty panel", DashboardPanel{}, nil},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := panelMetrics(tc.panel)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) {
				t.Errorf("panelMetrics(%+v) = %v, want %v", tc.panel, got, tc.want)
			}
		})
	}
}

// The multi-target PUT round-trip: a panel naming several series (metric plus
// metrics) and the auto-expire flag echo back and persist; a legacy
// single-metric document still PUTs and keeps its metric with no series
// entries (the empty metrics list is omitted on the wire, `omitempty`).
func TestDashboardConfigPutMultiSeriesRoundTrip(t *testing.T) {
	r := newConfigRegistry(t, DefaultConfig())
	h := r.dashboardConfigHandler()

	doc := `{"version":1,"panels":[
	           {"id":"p1","metric":"queue_depth","metrics":["events_total","job_duration_seconds"],
	            "auto_expire":true,"chart_type":"line","unit":"reqs","scale":"log",
	            "warn_threshold":10,"crit_threshold":90,"size":"8x4"},
	           {"id":"p2","metric":"legacy_single","chart_type":"bars"}],
	         "order":{"all_metrics":[],"hooks":[],"endpoints":[]}}`
	rec := configRequest(h, http.MethodPut, doc)
	if rec.Code != 200 {
		t.Fatalf("PUT status = %d, body %s", rec.Code, rec.Body.String())
	}
	saved := decodeConfig(t, rec)
	if len(saved.Panels) != 2 {
		t.Fatalf("echoed panels = %+v, want 2", saved.Panels)
	}
	multi := saved.Panels[0]
	if multi.Metric != "queue_depth" {
		t.Errorf("primary series = %q, want queue_depth", multi.Metric)
	}
	if fmt.Sprint(multi.Metrics) != fmt.Sprint([]string{"events_total", "job_duration_seconds"}) {
		t.Errorf("series list = %v, want [events_total job_duration_seconds]", multi.Metrics)
	}
	if !multi.AutoExpire {
		t.Error("auto_expire = false, want true")
	}
	if multi.Unit != "reqs" || multi.Scale != "log" || multi.WarnThreshold != 10 || multi.CritThreshold != 90 {
		t.Errorf("unit/scale/thresholds not echoed: %+v", multi)
	}
	// Backward compatibility: the legacy panel keeps its metric and no
	// series entries. The metrics array itself is absent from the wire for
	// an empty list (`metrics,omitempty` omits even a normalized empty
	// slice), so the decoded field is nil — the in-memory document still
	// carries the array.
	legacy := saved.Panels[1]
	if legacy.Metric != "legacy_single" || len(legacy.Metrics) != 0 {
		t.Errorf("legacy panel = %+v, want metric kept, no series entries", legacy)
	}

	rec = configRequest(h, http.MethodGet, "")
	got := decodeConfig(t, rec)
	if len(got.Panels) != 2 {
		t.Fatalf("GET after PUT = %+v, want 2 panels", got.Panels)
	}
	if fmt.Sprint(got.Panels[0].Metrics) != fmt.Sprint([]string{"events_total", "job_duration_seconds"}) {
		t.Errorf("persisted series list = %v", got.Panels[0].Metrics)
	}
	if !got.Panels[0].AutoExpire {
		t.Error("persisted auto_expire = false, want true")
	}
	if got.Panels[1].Metric != "legacy_single" || len(got.Panels[1].Metrics) != 0 {
		t.Errorf("persisted legacy panel = %+v, want metric kept, no series entries", got.Panels[1])
	}
}

// The extended panel vocabulary validates on PUT: an empty entry inside
// metrics is rejected, one metric naming two panels (a series claimed twice)
// is rejected, and crit must not undercut warn. None of these may slip
// through as a 200 with a half-valid document.
func TestDashboardConfigPutPanelValidationCases(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"empty metrics entry", `{"version":1,"panels":[{"id":"p1","metric":"m1","metrics":[""]}]}`},
		{"series claimed by two panels", `{"version":1,"panels":[{"id":"p1","metric":"queue_depth"},{"id":"p2","metric":"events_total","metrics":["queue_depth"]}]}`},
		{"crit below warn", `{"version":1,"panels":[{"id":"p1","metric":"m1","warn_threshold":10,"crit_threshold":5}]}`},
		{"negative threshold", `{"version":1,"panels":[{"id":"p1","metric":"m1","warn_threshold":-1}]}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := newConfigRegistry(t, DefaultConfig())
			rec := configRequest(r.dashboardConfigHandler(), http.MethodPut, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400, body %s", rec.Code, rec.Body.String())
			}
			var e map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &e); err != nil {
				t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
			}
			if e["error"] == "" {
				t.Error("error body missing error message")
			}
		})
	}
}

// panelThresholdsValid is the threshold arithmetic behind validatePanelPut:
// both thresholds must be non-negative, and when both are set crit must not
// undercut warn. Zero means unset, so a warn-only or crit-only panel is
// coherent whatever the other side carries.
func TestPanelThresholdsValid(t *testing.T) {
	tests := []struct {
		name string
		warn float64
		crit float64
		want bool
	}{
		{"both unset", 0, 0, true},
		{"warn only", 10, 0, true},
		{"crit only", 0, 90, true},
		{"crit at warn", 10, 10, true},
		{"crit above warn", 10, 90, true},
		{"crit below warn", 10, 5, false},
		{"negative warn", -1, 0, false},
		{"negative crit", 0, -1, false},
		{"both negative", -5, -1, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := panelThresholdsValid(&DashboardPanel{WarnThreshold: tc.warn, CritThreshold: tc.crit})
			if got != tc.want {
				t.Errorf("panelThresholdsValid(warn=%v, crit=%v) = %v, want %v", tc.warn, tc.crit, got, tc.want)
			}
		})
	}
}

// validatePanelExtras checks the chart-capabilities vocabulary on PUT: the
// series entries must be non-empty, and unit/scale must come from their
// fixed sets (or stay empty). Each violation names its own 400 message; a
// valid panel passes.
func TestValidatePanelExtrasVocabulary(t *testing.T) {
	valid := DashboardPanel{Metrics: []string{"a", "b"}, Unit: "reqs", Scale: "log"}
	if ok := validatePanelExtras(&valid, httptest.NewRecorder()); !ok {
		t.Error("valid extras rejected")
	}

	tests := []struct {
		name    string
		panel   DashboardPanel
		wantMsg string
	}{
		{"empty series entry", DashboardPanel{Metrics: []string{"a", ""}}, "panel metrics entries must be non-empty metric names"},
		{"unknown unit", DashboardPanel{Unit: "furlongs"}, "panel unit must be one of: bytes, ms, s, percent, currency, reqs"},
		{"unknown scale", DashboardPanel{Scale: "sqrt"}, "panel scale must be linear, log, or empty"},
		{"crit below warn", DashboardPanel{WarnThreshold: 10, CritThreshold: 5}, "panel crit_threshold must be >= warn_threshold (0 = unset)"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			if validatePanelExtras(&tc.panel, rec) {
				t.Fatalf("invalid panel accepted: %+v", tc.panel)
			}
			if rec.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", rec.Code)
			}
			var body map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("error body is not valid JSON: %q", rec.Body.String())
			}
			if body["error"] != tc.wantMsg {
				t.Errorf("error = %q, want %q", body["error"], tc.wantMsg)
			}
		})
	}
}
