package golens

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MountUI registers the HTMX dashboard routes on the given mux. The dashboard
// is server-side rendered; HTMX polls the data endpoint at the configured
// interval. Passing nil for mux uses http.DefaultServeMux.
//
// If declarative admin auth is configured (UI.Auth), every dashboard route is
// wrapped with HTTP Basic Auth before mounting. With auth disabled the raw
// handlers are mounted unprotected — advanced users can instead skip MountUI
// and wrap DashboardHandler / DataHandler in their own security middleware.
func (r *Registry) MountUI(mux *http.ServeMux) {
	if mux == nil {
		mux = http.DefaultServeMux
	}
	if !r.cfg.UI.Enabled {
		return
	}

	// wrap applies the built-in basic-auth decorator only when configured.
	wrap := func(h http.HandlerFunc) http.Handler {
		if r.auth.active() {
			return r.basicAuth(h)
		}
		return h
	}

	mux.Handle("/metrics", wrap(r.DashboardHandler))
	mux.Handle("/metrics/data", wrap(r.DataHandler))
	mux.Handle("/metrics/data/", wrap(r.DataHandler))
	mux.Handle("/metrics/hooks", wrap(r.HooksHandler))
	mux.Handle("/metrics/endpoints", wrap(func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.EndpointLatency())
	}))
	mux.Handle("/metrics/cardinality", wrap(func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.CardinalitySnapshots())
	}))
	mux.Handle("/metrics/history", wrap(r.metricsHistoryHandler()))
	mux.Handle("/metrics/export", wrap(r.metricsExportHandler()))
	mux.Handle("/metrics/config", wrap(r.dashboardConfigHandler()))
	mux.Handle("/metrics/static/", wrap(staticHandler.ServeHTTP))
	mux.Handle("/favicon.ico", wrap(r.faviconHandler))
	mux.Handle("GET /metrics/embed/{kind}/{id}", wrap(r.embedHandler()))

	// Alert subsystem routes.
	if r.alerter != nil {
		mux.Handle("/metrics/alerts", wrap(r.alertsPageHandler()))
		mux.Handle("/metrics/alerts/status", wrap(r.alertStatusHandler()))
		mux.Handle("/metrics/alerts/rules", wrap(r.alertRulesHandler()))
		mux.Handle("/metrics/alerts/rules/", wrap(r.alertRuleDeleteHandler()))
		mux.Handle("/metrics/alerts/log", wrap(r.alertLogHandler()))
		mux.Handle("/metrics/alerts/templates", wrap(r.alertTemplatesHandler()))
	}
}

// staticAssets holds the vendored dashboard assets (stylesheet, page scripts,
// pinned htmx and Alpine builds) so the dashboard renders with no CDN or
// network dependencies — safe to run air-gapped.
//
//go:embed ui/static
var staticAssets embed.FS

// staticHandler serves the embedded assets under /metrics/static/. Directory
// paths (including the bare prefix) are rejected so the FileServer never
// renders a listing of the asset names.
var staticHandler = func() http.Handler {
	sub, err := fs.Sub(staticAssets, "ui/static")
	if err != nil {
		panic("golens: embedded static assets missing: " + err.Error())
	}
	files := http.FileServer(http.FS(sub))
	return http.StripPrefix("/metrics/static/", http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		// StripPrefix reduces the bare prefix to an empty path; both it and
		// any trailing-slash path would render a directory listing.
		if req.URL.Path == "" || strings.HasSuffix(req.URL.Path, "/") {
			http.NotFound(w, req)
			return
		}
		files.ServeHTTP(w, req)
	}))
}()

// DashboardHandler is the raw, unprotected handler that renders the main
// dashboard HTML. Exposed so advanced users can mount it behind their own
// authentication middleware (JWT, sessions, OAuth, ...).
func (r *Registry) DashboardHandler(w http.ResponseWriter, req *http.Request) {
	r.metricsPageHandler().ServeHTTP(w, req)
}

// DataHandler is the raw, unprotected handler for /metrics/data (JSON snapshot
// or HTMX fragment). Exposed for custom-middleware wrapping.
func (r *Registry) DataHandler(w http.ResponseWriter, req *http.Request) {
	r.metricsDataHandler().ServeHTTP(w, req)
}

// HooksHandler is the raw, unprotected handler for /metrics/hooks (JSON snapshot
// or HTMX fragment). Exposed for custom-middleware wrapping.
func (r *Registry) HooksHandler(w http.ResponseWriter, req *http.Request) {
	r.hooksDataHandler().ServeHTTP(w, req)
}

// EndpointsHTTPHandler returns per-endpoint latency snapshots (p50/p95/p99) as
// JSON, for the endpoint-percentile chart. Returns nil if the UI is disabled.
func (r *Registry) EndpointsHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.EndpointLatency())
	})
}

// CardinalityHTTPHandler returns per-metric cardinality snapshots as JSON,
// showing unique label series counts and dropped samples. Returns nil if the
// UI is disabled.
func (r *Registry) CardinalityHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.CardinalitySnapshots())
	})
}

// MetricsHTTPHandler returns the dashboard page handler, for routers that need
// to mount routes individually (e.g. Gin). Returns nil if the UI is disabled.
func (r *Registry) MetricsHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return r.metricsPageHandler()
}

// MetricsDataHTTPHandler returns the metrics data handler (JSON or HTMX
// fragment) for individual route mounting. Returns nil if the UI is disabled.
func (r *Registry) MetricsDataHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return r.metricsDataHandler()
}

// HistoryHTTPHandler returns the metrics history handler for time-series data.
// Returns nil if the UI is disabled.
func (r *Registry) HistoryHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return r.metricsHistoryHandler()
}

// EmbedHTTPHandler returns the raw, unprotected embed handler for mounting on
// custom routers. Returns nil if the UI is disabled.
func (r *Registry) EmbedHTTPHandler() http.Handler {
	if !r.cfg.UI.Enabled {
		return nil
	}
	return r.embedHandler()
}

// AlertsPageHTTPHandler returns the alerts dashboard page handler.
// Returns nil if alerts are disabled.
func (r *Registry) AlertsPageHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertsPageHandler()
}

// AlertStatusHTTPHandler returns the alert firing-status handler
// (GET /metrics/alerts/status, body {firing: n}). Returns nil if alerts are
// disabled.
func (r *Registry) AlertStatusHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertStatusHandler()
}

// AlertRulesHTTPHandler returns the alert rules CRUD handler (GET list, POST create/update).
// Returns nil if alerts are disabled.
func (r *Registry) AlertRulesHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertRulesHandler()
}

// AlertRulesDeleteHTTPHandler returns the alert rule delete handler (DELETE /rules/{id}).
// Returns nil if alerts are disabled.
func (r *Registry) AlertRulesDeleteHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertRuleDeleteHandler()
}

// AlertLogHTTPHandler returns the alert log handler (GET).
// Returns nil if alerts are disabled.
func (r *Registry) AlertLogHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertLogHandler()
}

// AlertTemplatesHTTPHandler returns the predefined email templates handler.
// Returns nil if alerts are disabled.
func (r *Registry) AlertTemplatesHTTPHandler() http.Handler {
	if r.alerter == nil {
		return nil
	}
	return r.alertTemplatesHandler()
}

// --- section rendering model -------------------------------------------------

// sectionItemView is one renderable item of a band: the persisted id plus the
// parsed fields its template branch needs. Kind selects the template:
// "block" for the well-known fixed blocks, a runtime unit id for the runtime
// charts, "hist" for a histogram-metric chart, "ep" for an endpoint chart;
// panel items never reach the server render (placed client-side).
type sectionItemView struct {
	ID   string
	Size string // effective span: the item's saved size, else the unit default
	Kind string
	// BlockActions gates the block's own w×h config row: chart units and
	// self-sized blocks (internals) carry it; blocks whose content is a card
	// grid (all-metrics, hooks) don't — their cards own the sizing, and a
	// second config row over the first card reads as a duplicate.
	BlockActions bool
	// Hist fields, filled for Kind "hist": the metric's name/description and
	// its bucket bounds preformatted for the legend.
	HistName   string
	HistDesc   string
	HistBounds []string
	// Endpoint fields, filled for Kind "ep".
	EpMethod string
	EpPath   string
}

// sectionView is one rendered dashboard band: its id/name plus the rendered
// items (blocks, chart units), in order. Pinned panels are placed client-side
// into the band's body (the panel slots never exist in the server render), so
// panel items are not part of a sectionView. Parent carries nesting: a band
// renders inside the band its Parent names, at unlimited depth.
type sectionView struct {
	ID        string
	Name      string
	Items     []sectionItemView
	Hidden    bool   // nothing to show yet: no rendered blocks and no panel items
	Parent    string // section id this band nests under; empty = top level
	Timeframe string // chart-window override for this band; empty = follow global
	hasPanels bool   // panel items exist (placed client-side), keeping the band visible
}

// secRender is one node of the recursive render tree: the band plus the page
// data its block templates read. A {{template}} invocation rebinds $ to its
// argument, so the page data must travel down the recursion with the band.
type secRender struct {
	Data map[string]interface{}
	*sectionView
	Children []*secRender
}

// buildSectionViews resolves the effective section list into renderable
// bands. The list must already be composite-expanded (expandSections).
// Content that is unavailable right now is dropped: the runtime units without
// runtime metrics, the hooks block without hook metrics, a histogram unit
// whose metric is gone, an endpoint unit whose endpoint has no traffic. A
// band left without any content starts hidden until the client places panels
// into it.
func buildSectionViews(secs []DashboardSection, runtimeEnabled bool, hookCards []metricCard, snaps []MetricSnapshot, eps []EndpointLatencySnapshot) []sectionView {
	histSnaps, epKeys := unitIndexes(snaps, eps)
	out := make([]sectionView, 0, len(secs))
	for _, s := range secs {
		v := sectionView{ID: s.ID, Name: s.Name, Parent: s.Parent, Timeframe: s.Timeframe}
		for _, item := range s.Items {
			view, ok := sectionItemFor(item, runtimeEnabled, len(hookCards) > 0, histSnaps, epKeys)
			if ok {
				v.Items = append(v.Items, view)
				continue
			}
			if !wellKnownBlocks[item.ID] && unitIDKind(item.ID) == "" {
				v.hasPanels = true // panel ids are placed client-side
			}
		}
		v.Hidden = len(v.Items) == 0 && !v.hasPanels
		out = append(out, v)
	}
	return out
}

// unitIndexes builds the availability lookups the unit resolvers use: the
// histogram metrics' snapshots by name, and the tracked endpoint keys
// (method\tPATH).
func unitIndexes(snaps []MetricSnapshot, eps []EndpointLatencySnapshot) (map[string]MetricSnapshot, map[string]bool) {
	histSnaps := make(map[string]MetricSnapshot, len(snaps))
	for _, s := range snaps {
		if s.Type == "histogram" {
			histSnaps[s.Name] = s
		}
	}
	epKeys := make(map[string]bool, len(eps))
	for _, e := range eps {
		epKeys[e.Method+"\t"+e.Path] = true
	}
	return histSnaps, epKeys
}

// sectionItemFor renders one persisted item into its view: the well-known
// blocks, the chart units (availability-filtered), or — reported as not-ok —
// a panel id (placed client-side, the band stays visible for it).
func sectionItemFor(item DashboardSectionItem, runtimeEnabled, hookOK bool, histSnaps map[string]MetricSnapshot, epKeys map[string]bool) (sectionItemView, bool) {
	if wellKnownBlocks[item.ID] {
		return blockItemView(item.ID, item.Size, hookOK)
	}
	switch unitIDKind(item.ID) {
	case UnitRTMemory, UnitRTCPU, UnitRTGoroutines, UnitIntSeries, UnitIntDropped, UnitIntCap, UnitIntCardTable:
		return fixedUnitView(item.ID, item.Size, runtimeEnabled)
	case "hist":
		return histItemView(item.ID, item.Size, histSnaps)
	case "ep":
		return epItemView(item.ID, item.Size, epKeys)
	}
	return sectionItemView{}, false
}

// fixedUnitView resolves a fixed-set chart unit (runtime or internals):
// runtime units drop while runtime metrics are disabled (internals units
// always render), each sized with its unit default when the item has none.
func fixedUnitView(id, size string, runtimeEnabled bool) (sectionItemView, bool) {
	isRuntime := id == UnitRTMemory || id == UnitRTCPU || id == UnitRTGoroutines
	if isRuntime && !runtimeEnabled {
		return sectionItemView{}, false
	}
	if size == "" {
		size = unitDefaultSizes[id]
	}
	return sectionItemView{ID: id, Size: size, Kind: id, BlockActions: true}, true
}

// blockItemView resolves a well-known block's view: dropped when its content
// is unavailable (hooks without hook metrics) or when it is a legacy chart
// composite that expansion somehow missed (defensive — nothing renderable).
// Card-grid blocks (all-metrics, hooks) carry no block-level config row —
// their cards own the sizing; internals, whose content has no per-card
// config, keeps it.
func blockItemView(id, size string, hookOK bool) (sectionItemView, bool) {
	if id == BlockHooks && !hookOK {
		return sectionItemView{}, false
	}
	if isCompositeBlock(id) {
		return sectionItemView{}, false
	}
	return sectionItemView{ID: id, Size: size, Kind: "block", BlockActions: id == BlockInternals}, true
}

// histItemView resolves a histogram unit: dropped when its metric is gone
// (or has no snapshot), carrying the metric's description and preformatted
// legend bounds.
func histItemView(id, size string, histSnaps map[string]MetricSnapshot) (sectionItemView, bool) {
	name := strings.TrimPrefix(id, UnitHistPrefix)
	snap, ok := histSnaps[name]
	if !ok {
		return sectionItemView{}, false
	}
	if size == "" {
		size = "8x4"
	}
	// Legend bounds mirror what the client derived from the data snapshots
	// before the units existed: every non-overflow bucket's upper bound, in
	// order.
	bounds := make([]string, 0, len(snap.Buckets))
	for _, b := range snap.Buckets {
		if !b.Overflow {
			bounds = append(bounds, fmtBound(b.UpperBound))
		}
	}
	return sectionItemView{
		ID: id, Size: size, Kind: "hist", BlockActions: true,
		HistName: name, HistDesc: snap.Description, HistBounds: bounds,
	}, true
}

// epItemView resolves an endpoint unit: dropped for a malformed id or an
// endpoint that no longer has traffic.
func epItemView(id, size string, epKeys map[string]bool) (sectionItemView, bool) {
	method, path, ok := parseEPUnitID(id)
	if !ok || !epKeys[method+"\t"+path] {
		return sectionItemView{}, false
	}
	if size == "" {
		size = "4x4"
	}
	return sectionItemView{ID: id, Size: size, Kind: "ep", BlockActions: true, EpMethod: method, EpPath: path}, true
}

// sectionTree links the flat view list into renderable roots: each band nests
// under the band its Parent names, children in list order. The loader heals
// broken pointers and the validator rejects cycles, so every list reaching
// this point is acyclic — which is what makes the recursive template safe; a
// band whose parent is nonetheless missing renders as a root so the server
// render and GET can never diverge on the layout.
func sectionTree(views []sectionView, data map[string]interface{}) []*secRender {
	nodes := make([]*secRender, len(views))
	byID := make(map[string]*secRender, len(views))
	for i := range views {
		nodes[i] = &secRender{Data: data, sectionView: &views[i]}
		byID[views[i].ID] = nodes[i]
	}
	roots := make([]*secRender, 0, len(views))
	for _, n := range nodes {
		if p, ok := byID[n.Parent]; ok && n.Parent != "" {
			p.Children = append(p.Children, n)
		} else {
			roots = append(roots, n)
		}
	}
	for _, r := range roots {
		settleHidden(r)
	}
	return roots
}

// settleHidden recomputes Hidden after linking: a band without rendered
// blocks or panels of its own still shows when a nested band below it has
// content. Returns whether the subtree has content.
func settleHidden(n *secRender) bool {
	content := len(n.Items) > 0 || n.hasPanels
	for _, c := range n.Children {
		if settleHidden(c) {
			content = true
		}
	}
	n.Hidden = !content
	return content
}

// metricsPageData builds the shared page-data map for both the dashboard page
// and embed documents. snaps are the snapshots the cards render from (the
// dashboard page passes all of them; a chart embed passes only the panel's).
// opts carries the per-panel chart/size overrides; a chart embed passes the
// single panel's options so its card renders with its saved span. The embed
// handler passes a filtered section list and embed=true; everything else
// (template, polling, client bootstrap) is identical — one rendering path,
// no second stack.
func (r *Registry) metricsPageData(snaps []MetricSnapshot, secs []DashboardSection, opts cardOptions, embed bool) map[string]interface{} {
	intervalMs := r.cfg.UI.PollInterval.Milliseconds()
	if intervalMs <= 0 {
		intervalMs = 5000
	}
	hookCards := buildHookCards(snaps, opts.CardSizes)
	r.dashMu.Lock()
	tf := r.dash.Timeframe
	r.dashMu.Unlock()
	// Legacy chart composites render as their individual chart units; on the
	// dashboard page, units that exist but are placed nowhere (a histogram
	// metric registered after the layout was saved, an endpoint seen since)
	// join the last band of their family, so new charts are never invisible.
	// Embeds render the placed units only.
	secs = r.expandSections(secs, !embed)
	secsJSON, err := json.Marshal(secs)
	if err != nil {
		secsJSON = []byte("[]")
	}
	// Annotations: alert firing timestamps per metric, rendered as event
	// markers over the time-series charts (empty set when alerts are off).
	annotations := map[string][]annotationView{}
	if r.alerter != nil {
		for _, e := range r.AlertLog(200) {
			annotations[e.Metric] = append(annotations[e.Metric], annotationView{T: e.FiredAt.Unix(), Label: e.RuleName})
		}
	}
	annotationsJSON, err := json.Marshal(annotations)
	if err != nil {
		annotationsJSON = []byte("{}")
	}
	data := map[string]interface{}{
		"PollMs":            intervalMs,
		"PollSec":           intervalMs / 1000,
		"Cards":             buildCardsOpts(snaps, opts),
		"HookCards":         hookCards,
		"SectionsJSON":      template.JS(secsJSON),
		"Timeframe":         tf,
		"Timeframes":        timeframeChoices,
		"Interval":          r.cfg.UI.PollInterval.String(),
		"RuntimeEnabled":    r.cfg.RuntimeMetrics.Enabled,
		"ProjectName":       r.cfg.ProjectName,
		"DashboardSubtitle": r.cfg.DashboardSubtitle,
		"MaxLabelSeries":    r.cfg.MaxLabelSeriesPerMetric,
		"AlertsEnabled":     r.alerter != nil,
		"HasNotifier":       r.alerter != nil && r.alerter.HasNotifier(),
		"PanelCols":         panelWidths(),
		"PanelRows":         panelHeights(),
		"Annotations":       template.JS(annotationsJSON),
		"Embed":             embed,
	}
	// The section tree carries the page data down the recursion, so the
	// block/unit templates keep reading it as $ at any depth.
	data["Sections"] = sectionTree(buildSectionViews(secs, r.cfg.RuntimeMetrics.Enabled, hookCards, snaps, r.EndpointLatency()), data)
	return data
}

// metricsPageHandler renders the full dashboard shell. The card grid is
// refreshed by HTMX polling /metrics/data.
func (r *Registry) metricsPageHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.dashMu.Lock()
		secs := r.effectiveSections(r.dash)
		r.dashMu.Unlock()
		data := r.metricsPageData(r.Snapshots(), secs, r.cardOptions(), false)
		// Render to a buffer first so a template error never produces a
		// half-written response (which would force a superfluous WriteHeader).
		var buf bytes.Buffer
		if err := dashboardTpl.Execute(&buf, data); err != nil {
			http.Error(w, "dashboard render error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(buf.Bytes())
	})
}

// metricsDataHandler returns either a full JSON snapshot (for HTMX fragments
// or programmatic clients) or an HTML fragment depending on Accept header.
// format=cards serves the UI card projection as JSON: the dashboard's poller
// patches card values from it in place (no grid HTML swap per poll).
func (r *Registry) metricsDataHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		name := req.URL.Query().Get("metric")
		if name != "" {
			if s, ok := r.Snapshot(name); ok {
				writeJSON(w, s)
				return
			}
			http.NotFound(w, req)
			return
		}
		if req.URL.Query().Get("format") == "cards" {
			writeJSON(w, buildCardsOpts(r.Snapshots(), r.cardOptions()))
			return
		}
		if wantsJSON(req) {
			writeJSON(w, r.Snapshots())
			return
		}
		// HTMX HTML fragment (the card grid).
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = chartsTpl.Execute(w, buildCardsOpts(r.Snapshots(), r.cardOptions()))
	})
}

var defaultDurations = map[string]time.Duration{
	"5m":  5 * time.Minute,
	"30m": 30 * time.Minute,
	"1h":  time.Hour,
	"4h":  4 * time.Hour,
	"12h": 12 * time.Hour,
	"24h": 24 * time.Hour,
	"1w":  7 * 24 * time.Hour,
}

// timeframeChoices is the dashboard selector's ordered choice list: the
// relative presets (keys of defaultDurations, in display order) with the
// custom start last. The custom choice fetches with ?start= instead of a
// ?duration= preset.
var timeframeChoices = []string{"5m", "30m", "1h", "4h", "12h", "24h", "1w", "custom"}

func (r *Registry) metricsHistoryHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		q := req.URL.Query()
		dur, ok := historyDuration(w, q)
		if !ok {
			return
		}
		agg := q.Get("agg")
		if agg != "" && !validAggregations[agg] {
			http.Error(w, "invalid agg; use avg,sum,min,max,p95,p99", http.StatusBadRequest)
			return
		}
		// Batch form: /metrics/history?names=a,b,c returns {name: HistorySeries}
		// so a panel grid costs one request per refresh.
		if namesParam := q.Get("names"); namesParam != "" {
			out := make(map[string]HistorySeries)
			for _, name := range strings.Split(namesParam, ",") {
				if name = strings.TrimSpace(name); name != "" {
					out[name] = r.HistoryAgg(name, dur, agg)
				}
			}
			writeJSON(w, out)
			return
		}
		name := q.Get("name")
		if name == "" {
			http.Error(w, "missing ?name= parameter", http.StatusBadRequest)
			return
		}
		writeJSON(w, r.HistoryAgg(name, dur, agg))
	}
}

// validAggregations is the ?agg= vocabulary accepted by /metrics/history:
// each roll-up window folds to one point value accordingly (avg default).
var validAggregations = map[string]bool{"avg": true, "sum": true, "min": true, "max": true, "p95": true, "p99": true}

// historyDuration resolves the request's chart window: ?start=<unix-seconds>
// (the custom timeframe's absolute "from") overrides the relative ?duration=
// presets. It writes the error response itself and reports whether the
// request may proceed.
func historyDuration(w http.ResponseWriter, q url.Values) (time.Duration, bool) {
	if startStr := q.Get("start"); startStr != "" {
		// Custom start: an absolute unix-seconds "from" overriding the
		// relative presets (the dashboard's custom timeframe choice).
		sec, err := strconv.ParseInt(startStr, 10, 64)
		if err != nil || sec <= 0 {
			http.Error(w, "invalid start; use unix seconds", http.StatusBadRequest)
			return 0, false
		}
		return time.Since(time.Unix(sec, 0)), true
	}
	durStr := q.Get("duration")
	if durStr == "" {
		durStr = "1h"
	}
	d, ok := defaultDurations[durStr]
	if !ok {
		http.Error(w, "invalid duration; use 5m,30m,1h,4h,12h,24h,1w", http.StatusBadRequest)
		return 0, false
	}
	return d, true
}

// hooksDataHandler returns hook metrics as JSON (raw or the card projection
// for the in-place poller) or an HTML fragment for HTMX.
func (r *Registry) hooksDataHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		cards := func() []metricCard { return buildHookCards(r.Snapshots(), r.cardOptions().CardSizes) }
		if req.URL.Query().Get("format") == "cards" {
			writeJSON(w, cards())
			return
		}
		if wantsJSON(req) {
			writeJSON(w, cards())
			return
		}
		// HTMX HTML fragment
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = chartsTpl.Execute(w, cards())
	})
}

// faviconBytes is embedded so the favicon resolves regardless of the
// process working directory.
//
//go:embed favicon.ico
var faviconBytes []byte

// faviconHandler serves the embedded favicon.ico
func (r *Registry) faviconHandler(w http.ResponseWriter, req *http.Request) {
	http.ServeContent(w, req, "favicon.ico", time.Time{}, bytes.NewReader(faviconBytes))
}

// wantsJSON reports whether the request prefers a JSON payload over the HTMX
// HTML fragment. Composite Accept headers ("application/json, */*" — the
// axios/fetch default) are matched per media range; bare "*/*" does not select
// JSON so browser navigations keep rendering HTML.
func wantsJSON(req *http.Request) bool {
	if req.URL.Query().Get("format") == "json" {
		return true
	}
	for _, part := range strings.Split(req.Header.Get("Accept"), ",") {
		media := strings.TrimSpace(strings.SplitN(part, ";", 2)[0])
		if media == "json" || media == "application/json" {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// --- alert handlers -------------------------------------------------------

// alertsPageHandler renders the alerts dashboard page.
func (r *Registry) alertsPageHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		hasNotifier := r.alerter != nil && r.alerter.HasNotifier()
		data := map[string]interface{}{
			"ProjectName":       r.cfg.ProjectName,
			"DashboardSubtitle": r.cfg.DashboardSubtitle,
			"HasNotifier":       hasNotifier,
		}
		var buf bytes.Buffer
		if err := alertsPageTpl.Execute(&buf, data); err != nil {
			http.Error(w, "alerts page render error", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write(buf.Bytes())
	}
}

// alertStatusHandler returns the current alert firing count as JSON, polling
// the dashboard's status dot and firing-count pill.
func (r *Registry) alertStatusHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, map[string]int{"firing": r.alerter.FiringCount()})
	}
}

// alertRulesHandler handles GET (list all rules) and POST (create/update a rule).
func (r *Registry) alertRulesHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		switch req.Method {
		case http.MethodGet:
			writeJSON(w, r.alerter.ListRules())

		case http.MethodPost:
			var rule AlertRule
			if err := json.NewDecoder(req.Body).Decode(&rule); err != nil {
				writeJSONError(w, "invalid JSON", http.StatusBadRequest)
				return
			}
			if rule.Name == "" || rule.Metric == "" {
				writeJSONError(w, "name and metric are required", http.StatusBadRequest)
				return
			}
			saved, err := r.alerter.AddRule(rule)
			if err != nil {
				writeJSONError(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(saved)

		default:
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	}
}

// alertRuleDeleteHandler handles DELETE /metrics/alerts/rules/{id}.
func (r *Registry) alertRuleDeleteHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodDelete {
			writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Extract ID from path: /metrics/alerts/rules/{id}
		id := strings.TrimPrefix(req.URL.Path, "/metrics/alerts/rules/")
		if id == "" || id == req.URL.Path {
			writeJSONError(w, "missing rule id", http.StatusBadRequest)
			return
		}
		if err := r.alerter.RemoveRule(id); err != nil {
			writeJSONError(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}

// metricsExportHandler serves GET /metrics/export: the named metrics' roll-up
// history over the requested window as CSV or JSON (default). ?names= is the
// comma list, ?format=csv|json the encoding, ?agg the point aggregation.
func (r *Registry) metricsExportHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.metricsExport(w, req)
	}
}

// metricsExport implements the /metrics/export query: window + aggregation +
// name-list validation, then the CSV or JSON encoding.
func (r *Registry) metricsExport(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	dur, ok := historyDuration(w, q)
	if !ok {
		return
	}
	agg := q.Get("agg")
	if agg != "" && !validAggregations[agg] {
		http.Error(w, "invalid agg; use avg,sum,min,max,p95,p99", http.StatusBadRequest)
		return
	}
	var names []string
	for _, n := range strings.Split(q.Get("names"), ",") {
		if n = strings.TrimSpace(n); n != "" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		http.Error(w, "missing ?names= parameter", http.StatusBadRequest)
		return
	}
	series := make([]HistorySeries, 0, len(names))
	for _, n := range names {
		series = append(series, r.HistoryAgg(n, dur, agg))
	}
	if q.Get("format") == "csv" {
		exportCSV(w, series)
		return
	}
	writeJSON(w, series)
}

// exportCSV writes the series roll-up as CSV with RFC 4180 quoting.
func exportCSV(w http.ResponseWriter, series []HistorySeries) {
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="golens-export.csv"`)
	writeCSVRow(w, []string{"metric", "timestamp", "value"})
	for _, s := range series {
		for _, p := range s.Points {
			writeCSVRow(w, []string{s.Name, strconv.FormatInt(p.T, 10), strconv.FormatFloat(p.V, 'f', -1, 64)})
		}
	}
}

// writeCSVRow writes one RFC 4180 row; fields are quoted only when they carry
// a delimiter, quote, or newline (the vocabulary is identifier-like, so
// fields carry no quotes in practice but the writer stays general).
func writeCSVRow(w http.ResponseWriter, fields []string) {
	for i, f := range fields {
		if i > 0 {
			_, _ = w.Write([]byte(","))
		}
		if strings.ContainsAny(f, ",\"\n") {
			f = `"` + strings.ReplaceAll(f, `"`, `""`) + `"`
		}
		_, _ = w.Write([]byte(f))
	}
	_, _ = w.Write([]byte("\r\n"))
}

// alertLogHandler returns the alert firing log as JSON.
func (r *Registry) alertLogHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.AlertLog(200))
	}
}

// alertTemplatesHandler returns the predefined email templates as JSON.
func (r *Registry) alertTemplatesHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		writeJSON(w, r.AlertTemplates())
	}
}

// --- card rendering model --------------------------------------------------

// metricCard is the UI-facing projection of a MetricSnapshot. It carries
// pre-formatted strings, the effective body view, and semantic style tokens so
// the templates stay logic-free. The JSON tags are the stable contract for the
// ?format=cards poll: the dashboard patches card DOM from this payload in
// place instead of swapping grid HTML (see pollCards in dashboard.js).
type metricCard struct {
	Snapshot     MetricSnapshot `json:"snapshot"`
	Badge        string         `json:"badge"`         // COUNTER / GAUGE / HISTOGRAM
	BadgeTone    string         `json:"badge_tone"`    // badge tone token: counter / gauge / histogram / unknown
	View         string         `json:"view"`          // body view: http / bars / gauge / number
	Size         string         `json:"size"`          // chart-grid span "WxH" (e.g. "8x4": 8 of 12 columns, 4 row units); "" default cell
	DisplayValue string         `json:"display_value"` // formatted numeric value
	Unit         string         `json:"unit"`          // value unit label
	Bars         []histBar      `json:"bars,omitempty"`
	HTTPColumns  []httpColumn   `json:"http_columns,omitempty"` // for the HTTP status card
	HTTPView     string         `json:"http_view"`              // status card column set: breakdown / totals
	// Gauge-specific fields
	NeedlePct int     `json:"needle_pct"` // 0..100 needle position for gauges
	NeedleDeg float64 `json:"needle_deg"` // -90..+90 SVG rotation matching NeedlePct across the dial arc
	MinValue  float64 `json:"min_value"`  // minimum value for gauge scale
	MaxValue  float64 `json:"max_value"`  // maximum value for gauge scale
}

type histBar struct {
	HeightPct int    `json:"height_pct"` // 0..100 relative to the busiest bucket
	Label     string `json:"label"`      // tooltip text, e.g. "≤0.005s: 50"
	Axis      string `json:"axis"`       // axis label, e.g. "0.005" or "+Inf"
	Zero      bool   `json:"zero"`       // empty bucket: rendered as a 1px hollow tick, not a bar
}

// annotationView is one event marker (an alert firing) rendered as a vertical
// tick over the time-series charts, keyed by the alert rule's metric name.
type annotationView struct {
	T     int64  `json:"t"`     // unix timestamp (seconds)
	Label string `json:"label"` // rule name, shown as the marker's tooltip
}

type httpColumn struct {
	Label        string  `json:"label"`         // e.g., "2xx", "3xx", "4xx", "5xx", "total"
	Value        float64 `json:"value"`         //
	DisplayValue string  `json:"display_value"` // formatted value
	HeightPct    int     `json:"height_pct"`    // 0..100 relative to total
	Tone         string  `json:"tone"`          // column tone token: s2xx / s3xx / s4xx / s5xx / total / errors
}

// cardOptions carries the persisted dashboard customization into the card
// builders: the HTTP status card view, per-panel chart/size overrides for
// pinned metrics, and per-card grid spans from card_sizes. Zero values mean
// server defaults.
type cardOptions struct {
	HTTPView  string
	CardSizes map[string]string         // metric name -> grid span "WxH"
	panels    map[string]DashboardPanel // keyed by metric name
}

// cardOptions snapshots the persisted dashboard document into builder options.
func (r *Registry) cardOptions() cardOptions {
	r.dashMu.Lock()
	d := r.dash
	r.dashMu.Unlock()
	o := cardOptions{HTTPView: d.HTTPCardView, CardSizes: d.CardSizes}
	if len(d.Panels) > 0 {
		o.panels = make(map[string]DashboardPanel, len(d.Panels))
		for _, p := range d.Panels {
			o.panels[p.Metric] = p
		}
	}
	return o
}

// applyCardDefaults fills the per-type badge, display, and view fields of a
// metric card. It is the single source of truth shared by the all-metrics
// (buildCards) and hooks (buildHookCards) builders so their defaults can never
// diverge per name-pattern. p carries the pinned panel's chart/size overrides;
// its zero value keeps the defaults derived from the metric kind, so persisted
// configs saved before these fields existed render unchanged. cardSizes
// (metric name -> grid span "WxH") gives individual cards their own span; an
// unset metric keeps the default cell.
func applyCardDefaults(c *metricCard, s MetricSnapshot, p DashboardPanel, cardSizes map[string]string) {
	applyCardBadge(c, s)
	c.View = resolveCardView(s, p)
	switch c.View {
	case "gauge":
		applyGaugeScale(c, s)
	case "bars":
		c.Bars = buildBars(s.Buckets)
	}
	applyCardSize(c, s, p, cardSizes)
}

// applyCardBadge fills the badge token and display value from the metric kind.
func applyCardBadge(c *metricCard, s MetricSnapshot) {
	switch s.Type {
	case "counter":
		c.Badge = "COUNTER"
		c.BadgeTone = "counter"
		c.DisplayValue = formatMetricValue(s.Name, s.Value)
	case "gauge":
		c.Badge = "GAUGE"
		c.BadgeTone = "gauge"
		c.DisplayValue = formatMetricValue(s.Name, s.Value)
	case "histogram":
		c.Badge = "HISTOGRAM"
		c.BadgeTone = "histogram"
		c.DisplayValue = fmtInt(float64(s.Count))
		c.Unit = "samples"
	default:
		c.Badge = "UNKNOWN"
		c.BadgeTone = "unknown"
		c.DisplayValue = formatMetricValue(s.Name, s.Value)
	}
}

// resolveCardView picks the card's effective body view: the panel's saved
// chart type when it can be honored, else the default derived from the metric
// kind. A saved bars type on a bucket-less non-histogram metric falls back to
// a number instead of an empty chart; a bucket-less histogram always keeps the
// (empty) bars chart, whether the bars view was saved or derived.
func resolveCardView(s MetricSnapshot, p DashboardPanel) string {
	switch {
	case p.ChartType == "gauge":
		return "gauge"
	case p.ChartType == "bars" && len(s.Buckets) > 0:
		return "bars"
	case p.ChartType == "line":
		return "line"
	case p.ChartType == "big-number":
		return "number"
	default:
		return defaultCardView(s)
	}
}

// applyCardSize resolves the card's grid span: the panel's saved width×height
// span wins, otherwise histograms get the wider span their bar rows need. ""
// renders the default 4×4 cell. Per-card sizes (card_sizes) apply when neither
// a panel size nor a default bars span is set — cards belong to the metric,
// not the placement, so the map wins over the "bars" default.
func applyCardSize(c *metricCard, s MetricSnapshot, p DashboardPanel, cardSizes map[string]string) {
	switch {
	case p.Size != "":
		c.Size = p.Size
	case cardSizes[s.Name] != "":
		c.Size = cardSizes[s.Name]
	case c.View == "bars":
		c.Size = "8x4"
	}
}

// defaultCardView maps a metric kind to its default dashboard body view.
func defaultCardView(s MetricSnapshot) string {
	switch s.Type {
	case "gauge":
		return "gauge"
	case "histogram":
		return "bars"
	default:
		return "number"
	}
}

// applyGaugeScale resolves the gauge scale (configured GaugeMin/GaugeMax win,
// otherwise smart defaults derived from the metric name) and computes the
// needle position.
func applyGaugeScale(c *metricCard, s MetricSnapshot) {
	minVal := s.GaugeMin
	maxVal := s.GaugeMax

	// Smart defaults based on metric name patterns
	if maxVal == 0 {
		maxVal = autoGaugeMax(s)
	}

	// Degenerate range (min == max, or inverted): widen it so the needle
	// percentage can never divide by zero — a flat scale is widened, never
	// NaN, never a pinned needle (same approach as Grafana).
	if maxVal <= minVal {
		maxVal = minVal + 1
	}

	c.MaxValue = maxVal
	c.MinValue = minVal
	pct := (s.Value - minVal) / (maxVal - minVal) * 100
	if pct > 100 {
		pct = 100
	}
	if pct < 0 {
		pct = 0
	}
	c.NeedlePct = int(pct)
	// The dial arc spans ±90° around vertical; map 0..100% onto -90..+90° so
	// the needle sweeps the whole arc. Rounded to shed float noise (pct*1.8
	// can land on 27.000000000000004) before the templates print it.
	c.NeedleDeg = math.Round((pct*1.8-90)*100) / 100
}

// autoGaugeMax picks a maximum gauge value from the metric name: percentage
// metrics read 0-100, ratio/rate metrics 0-1, memory metrics twice the
// current value (min 1MB), everything else 50% headroom above the current
// value (min 10).
func autoGaugeMax(s MetricSnapshot) float64 {
	lowerName := strings.ToLower(s.Name)
	switch {
	case strings.Contains(lowerName, "percent") || strings.Contains(lowerName, "pct"):
		return 100 // Percentage metrics
	case strings.Contains(lowerName, "ratio") || strings.Contains(lowerName, "rate"):
		return 1 // Ratio/rate metrics
	case strings.Contains(lowerName, "bytes") || strings.Contains(lowerName, "mem"):
		maxVal := s.Value * 2 // Memory metrics: 2x current value
		if maxVal < 1024*1024 {
			maxVal = 1024 * 1024
		} // Min 1MB
		return maxVal
	default:
		maxVal := s.Value * 1.5 // Default: 50% headroom
		if maxVal < 10 {
			maxVal = 10
		} // Minimum scale
		return maxVal
	}
}

func buildCards(snaps []MetricSnapshot) []metricCard {
	return buildCardsOpts(snaps, cardOptions{})
}

// buildCardsOpts builds the All Metrics grid, honoring the persisted
// dashboard customization (HTTP card view, per-panel chart/size overrides).
func buildCardsOpts(snaps []MetricSnapshot, o cardOptions) []metricCard {
	cards := make([]metricCard, 0, len(snaps))
	for _, s := range snaps {
		// Skip HTTP metrics (they'll be grouped into a single card),
		// the runtime-health gauges (runtime-health block), and hook
		// metrics (hooks section).
		if isHTTPMetric(s.Name) || isRuntimeMetric(s.Name) || isHookMetric(s.Name) {
			continue
		}
		c := metricCard{Snapshot: s}
		applyCardDefaults(&c, s, o.panels[s.Name], o.CardSizes)
		cards = append(cards, c)
	}

	// Add HTTP request card first if any HTTP metrics exist. Its default
	// span is the full row, but a saved card_sizes entry (the card's own
	// width×height dropdowns) overrides it like every other card.
	if httpCards := buildHTTPCardView(snaps, o.HTTPView); httpCards != nil {
		if size := o.CardSizes["http_requests_total"]; size != "" {
			httpCards[0].Size = size
		}
		cards = append(httpCards, cards...)
	}

	return cards
}

// buildHookCards creates cards for hook-related metrics. cardSizes gives
// individual hook cards their saved span (the same per-metric map the All
// Metrics cards read — a card's size is the metric's, not the surface's).
func buildHookCards(snaps []MetricSnapshot, cardSizes map[string]string) []metricCard {
	cards := make([]metricCard, 0, len(snaps))
	for _, s := range snaps {
		if !isHookMetric(s.Name) {
			continue
		}
		c := metricCard{Snapshot: s}
		applyCardDefaults(&c, s, DashboardPanel{Size: cardSizes[s.Name]}, nil)
		cards = append(cards, c)
	}
	return cards
}

// isHookMetric returns true if the metric name suggests it's hook-related
func isHookMetric(name string) bool {
	lowerName := strings.ToLower(name)
	return strings.Contains(lowerName, "hook") || strings.Contains(lowerName, "webhook")
}

// ownHTTPMetrics is the module's exact HTTP metric-name set: the canonical
// RED metrics (registry.go registerCanonicalMetrics) plus their fixed
// per-class children (httpStatusClasses). Membership is exact — a substring
// match would swallow caller metrics that merely mention request/response
// (e.g. wings_requests_total) into both the card-grid skip and the HTTP
// card's totals.
var ownHTTPMetrics = func() map[string]bool {
	names := []string{"http_requests_total", "http_request_errors_total", "http_request_duration_seconds"}
	for _, class := range httpStatusClasses {
		names = append(names, "http_requests_total_"+class)
	}
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}()

// isHTTPMetric reports whether name is one of the module's own HTTP metrics:
// exact membership in ownHTTPMetrics, no substring guessing.
func isHTTPMetric(name string) bool {
	return ownHTTPMetrics[strings.ToLower(name)]
}

// httpStatusClasses are the fixed per-class request counters the RED
// middleware emits (zero label cardinality). The HTTP status card reads them
// by exact name because the labeled parent metric only carries the last-seen
// label set — one value series per name is a core design decision.
var httpStatusClasses = [...]string{"2xx", "3xx", "4xx", "5xx"}

// HTTP status card views.
const (
	httpViewBreakdown = "breakdown" // 2xx-5xx columns + total (default)
	httpViewTotals    = "totals"    // total + errors
)

func buildHTTPCard(snaps []MetricSnapshot) []metricCard {
	return buildHTTPCardView(snaps, httpViewBreakdown)
}

// buildHTTPCardView builds the single HTTP status card from the middleware's
// fixed per-class counters. view selects the column set: breakdown (2xx-5xx +
// total) or totals (total + errors). The errors counter is a subset of 4xx+5xx
// (the middleware counts the same requests), so it is shown alongside the
// total but never added into it.
func buildHTTPCardView(snaps []MetricSnapshot, view string) []metricCard {
	byName := make(map[string]float64, len(snaps))
	for _, s := range snaps {
		byName[s.Name] = s.Value
	}

	var classes [len(httpStatusClasses)]float64
	classSum := 0.0
	for i, class := range httpStatusClasses {
		classes[i] = byName["http_requests_total_"+class]
		classSum += classes[i]
	}

	// Without per-class data the breakdown view would render five zero
	// columns under a parent-only total — absence styled as a populated
	// breakdown. Collapse to the totals view until the class counters
	// record requests.
	if view != httpViewTotals && classSum == 0 {
		view = httpViewTotals
	}

	sumErrors, sumOther := httpMetricTotals(snaps, classSum)

	totalHTTP := classSum + sumOther
	if totalHTTP == 0 {
		return nil
	}

	columns := httpColumnsFor(view, classes, totalHTTP, sumErrors)
	httpColumnHeights(columns)

	// Create a single card with all HTTP metrics
	card := metricCard{
		Snapshot:     MetricSnapshot{Name: "http_requests_total", Description: "HTTP requests by status"},
		Badge:        "COUNTER",
		BadgeTone:    "counter",
		View:         "http",
		Size:         "12x4", // the HTTP card spans the full row
		DisplayValue: fmtInt(totalHTTP),
		Unit:         "requests",
		HTTPColumns:  columns,
		HTTPView:     view,
	}

	return []metricCard{card}
}

// httpMetricTotals sums the HTTP metrics the per-class counters do not
// already account for. The per-class children are read directly by the
// caller; the labeled parent counts the same requests, so it only feeds the
// totals when it is the only total available (no children recorded yet).
// Error-specific metrics are counted separately from the rest.
func httpMetricTotals(snaps []MetricSnapshot, classSum float64) (sumErrors, sumOther float64) {
	for _, s := range snaps {
		if !isHTTPMetric(s.Name) {
			continue
		}
		lowerName := strings.ToLower(s.Name)
		if strings.HasPrefix(lowerName, "http_requests_total") &&
			!(lowerName == "http_requests_total" && classSum == 0) {
			continue
		}
		if strings.Contains(lowerName, "error") {
			sumErrors += s.Value
			continue
		}
		sumOther += s.Value
	}
	return sumErrors, sumOther
}

// httpColumnsFor renders the card's column set for the selected view:
// totals (total + errors) or breakdown (2xx-5xx + total).
func httpColumnsFor(view string, classes [len(httpStatusClasses)]float64, totalHTTP, sumErrors float64) []httpColumn {
	var columns []httpColumn
	if view == httpViewTotals {
		columns = []httpColumn{
			{Label: "total", Value: totalHTTP, Tone: "total"},
			{Label: "errors", Value: sumErrors, Tone: "errors"},
		}
	} else {
		columns = []httpColumn{
			{Label: "2xx", Value: classes[0], Tone: "s2xx"},
			{Label: "3xx", Value: classes[1], Tone: "s3xx"},
			{Label: "4xx", Value: classes[2], Tone: "s4xx"},
			{Label: "5xx", Value: classes[3], Tone: "s5xx"},
			{Label: "total", Value: totalHTTP, Tone: "total"},
		}
	}

	// Format display values for columns
	for i := range columns {
		columns[i].DisplayValue = formatCount(columns[i].Value)
	}
	return columns
}

// httpColumnHeights fills each column's bar height relative to the tallest
// value, with a minimum visible height for non-zero columns.
func httpColumnHeights(columns []httpColumn) {
	maxVal := 0.0
	for _, col := range columns {
		if col.Value > maxVal {
			maxVal = col.Value
		}
	}

	for i := range columns {
		if maxVal > 0 {
			columns[i].HeightPct = int((columns[i].Value / maxVal) * 100)
			if columns[i].HeightPct < 2 {
				columns[i].HeightPct = 2 // Minimum visible height
			}
		}
	}
}

func sumMetrics(snaps []MetricSnapshot) float64 {
	sum := 0.0
	for _, s := range snaps {
		sum += s.Value
	}
	return sum
}

// buildBars turns histogram buckets into render-ready bars. The busiest bucket
// is 100% height; empty buckets render as a 1px hollow baseline tick (Zero
// sets the style hook) so the axis stays legible without implying data.
func buildBars(buckets []BucketSnapshot) []histBar {
	var max int64
	for _, b := range buckets {
		if b.Count > max {
			max = b.Count
		}
	}
	bars := make([]histBar, 0, len(buckets))
	for _, b := range buckets {
		h := 0
		if max > 0 && b.Count > 0 {
			h = int(b.Count * 100 / max)
			if h < 2 {
				h = 2
			}
		}
		var label, axis string
		if b.Overflow {
			label = "+Inf: " + strconv.FormatInt(b.Count, 10)
			axis = "+Inf"
		} else {
			s := fmtBound(b.UpperBound)
			label = "≤" + s + "s: " + strconv.FormatInt(b.Count, 10)
			axis = s
		}
		bars = append(bars, histBar{HeightPct: h, Label: label, Axis: axis, Zero: b.Count == 0})
	}
	return bars
}

func fmtInt(v float64) string { return strconv.FormatFloat(v, 'f', 0, 64) }
func fmtFloat(v float64) string {
	if v == float64(int64(v)) {
		return strconv.FormatFloat(v, 'f', 0, 64)
	}
	return strconv.FormatFloat(v, 'f', 2, 64)
}

// formatMetricValue applies intelligent formatting based on metric name patterns.
// Memory-related metrics get byte formatting (KB/MB/GB), large counts get K/M suffixes.
func formatMetricValue(name string, v float64) string {
	// Memory-related metrics: use byte formatting
	lowerName := strings.ToLower(name)
	if strings.Contains(lowerName, "bytes") || strings.Contains(lowerName, "alloc") ||
		strings.Contains(lowerName, "heap") || strings.Contains(lowerName, "memstats") ||
		strings.Contains(lowerName, "sys") && strings.Contains(lowerName, "mem") {
		return formatBytes(v)
	}
	// Large counts: use K/M formatting
	if v >= 1000 {
		return formatCount(v)
	}
	// Default: regular float formatting
	return fmtFloat(v)
}

// formatBytes formats a byte value as KB/MB/GB
func formatBytes(b float64) string {
	if b < 1024 {
		return strconv.FormatFloat(b, 'f', 0, 64) + " B"
	}
	if b < 1024*1024 {
		return strconv.FormatFloat(b/1024, 'f', 1, 64) + " KB"
	}
	if b < 1024*1024*1024 {
		return strconv.FormatFloat(b/(1024*1024), 'f', 1, 64) + " MB"
	}
	return strconv.FormatFloat(b/(1024*1024*1024), 'f', 2, 64) + " GB"
}

// formatCount formats a large number with K/M suffixes
func formatCount(n float64) string {
	if n < 1000 {
		return strconv.FormatFloat(n, 'f', 0, 64)
	}
	if n < 1e6 {
		return strconv.FormatFloat(n/1e3, 'f', 1, 64) + "K"
	}
	return strconv.FormatFloat(n/1e6, 'f', 1, 64) + "M"
}

// fmtBound formats a histogram bucket boundary with up to 3 decimals and no
// trailing zeros, so 0.005 and 0.01 don't collide on the axis.
func fmtBound(v float64) string {
	s := strconv.FormatFloat(v, 'f', 3, 64)
	for len(s) > 0 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	return s
}

// formatFloat is retained for template/test reuse.
func formatFloat(f float64) string { return fmtFloat(f) }

var tmplFuncs = template.FuncMap{
	"fmt": fmtFloat,
}

// The dashboard shell. Markup uses semantic classes defined in
// ui/static/styles.css; behavior lives in ui/static/{common,dashboard}.js and
// the pinned Alpine build, all served from /metrics/static/. The inline
// bootstrap publishes server-rendered values (poll interval, notifier flag)
// for the scripts; the theme guard stays inline because it must run pre-paint.
const dashboardSrc = `<!DOCTYPE html>
<html lang="en" x-data="{}">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<link rel="icon" type="image/x-icon" href="/favicon.ico">
<title>{{.ProjectName}} Metrics{{if .Embed}} — Embed{{end}}</title>
<link rel="stylesheet" href="/metrics/static/styles.css">
<script src="/metrics/static/htmx.min.js" defer></script>
<script>
  window.GoLensConfig = { pollMs: {{.PollMs}}, hasNotifier: {{if .HasNotifier}}true{{else}}false{{end}}, alertsEnabled: {{if .AlertsEnabled}}true{{else}}false{{end}}, sections: {{.SectionsJSON}}, panelCols: {{.PanelCols}}, panelRows: {{.PanelRows}}, annotations: {{.Annotations}} };
</script>
<script>
  // Apply the saved theme before paint to avoid a flash of the wrong theme.
  (function(){
    var t = 'dark';
    try { t = localStorage.getItem('golens.theme') || 'dark'; } catch(e){}
    var c = document.documentElement.classList;
    c.add(t === 'light' ? 'light' : 'dark');
    c.remove(t === 'light' ? 'dark' : 'light');
  })();
</script>
<script src="/metrics/static/common.js" defer></script>
<script src="/metrics/static/dashboard.js" defer></script>
<script defer src="/metrics/static/alpine.min.js"></script>
</head>
<body data-embed="{{if .Embed}}1{{end}}">

{{if not .Embed}}
<!-- Header -->
<header class="topbar">
  <div class="wrap topbar-inner row">
    <div class="brand grow">
      <span class="brand-dot" id="brand-dot"></span>
      <h1 class="brand-title">{{.ProjectName}}</h1>
      <span class="brand-sub">{{.DashboardSubtitle}}</span>
    </div>
    <input id="search" type="text" placeholder="Search metrics..." aria-label="Search metrics" class="search" oninput="applyFilter()">
    <button onclick="document.body.dataset.add='1'" class="btn edit-only">+ Add Chart</button>
    {{if .AlertsEnabled}}
    <a href="/metrics/alerts" class="btn">Alerts</a>
    <span id="alert-count" class="status-pill status-pill-alert" hidden></span>
    <button onclick="document.body.dataset.alertAdd='1'" class="btn">+ Add Alert</button>
    {{end}}
    <!-- Dashboard timeframe: one global choice; a band's own selector
         (template "sec") overrides it for that band's charts. "custom" swaps
         the relative window for a start moment picked below. -->
    <select id="tf-global" class="input tf-select" title="Dashboard timeframe" aria-label="Dashboard timeframe" onchange="setGlobalTimeframe(this.value)">
      {{$cur := .Timeframe}}{{if not $cur}}{{$cur = "1h"}}{{end}}{{range .Timeframes}}<option value="{{.}}"{{if eq $cur .}} selected{{end}}>{{.}}</option>{{end}}
    </select>
    <input id="tf-start" type="datetime-local" class="input tf-start" title="Custom start time" aria-label="Custom start time" hidden onchange="setCustomStart(this.value)">
    <select id="agg-select" class="input tf-select" title="Point aggregation" aria-label="Aggregation" onchange="setAgg(this.value)">
      <option value="avg">avg</option><option value="sum">sum</option><option value="min">min</option><option value="max">max</option><option value="p95">p95</option><option value="p99">p99</option>
    </select>
    <label class="pause-toggle">
      <input type="checkbox" class="check" id="pause-check" onchange="setPaused(this.checked)"> pause
    </label>
    <label class="pause-toggle">
      <input type="checkbox" class="check" id="zeroed-toggle" onchange="setZeroedCollapsed(this.checked)"> collapse zeroed
    </label>
    <button onclick="resetLayout()" class="btn edit-only" title="Reset layout: clears pinned charts, ordering, sections, and saved layout">Reset layout</button>
    <button id="edit-toggle" class="btn btn-icon" title="toggle layout editing" aria-pressed="false" onclick="toggleEditMode()">&#9998;</button>
    <!-- Cooldown ring: depletes over the poll interval, resets on each HTMX refresh -->
    <div class="cooldown" title="time until next refresh — polling pauses while paused">
      <svg viewBox="0 0 36 36">
        <circle cx="18" cy="18" r="14" fill="none" stroke="#1e293b" stroke-width="3"></circle>
        <circle id="cooldown-ring" cx="18" cy="18" r="14" fill="none" stroke="#34d399" stroke-width="3" stroke-linecap="round"></circle>
      </svg>
      <span id="cooldown-label" class="cooldown-label">{{.PollSec}}</span>
    </div>
    <!-- Theme toggle -->
    <button id="theme-toggle" title="toggle theme" onclick="toggleTheme()" class="btn btn-icon">🌙</button>
  </div>
</header>
{{end}}

<main class="wrap stack">
  {{range .Sections}}{{template "sec" .}}{{end}}
</main>

<!-- One band, rendered recursively: items first, then nested child bands.
     The parent graph is validated acyclic, so the recursion always halts;
     htmx swap targets key on element ids, which stay globally unique at any
     depth. -->
{{define "sec"}}
<section class="dash-section" data-section="{{.ID}}" data-name="{{.Name}}"{{if .Hidden}} hidden{{end}}>
  <!-- Whole header is one collapse click target (rule + name + chevron);
       the rename input below exists only in edit mode. -->
  <div class="sec-head" role="button" tabindex="0" aria-label="Toggle section">
    <span class="sec-rule sec-rule-lead"></span>
    <span class="sec-name">{{.Name}}</span>
    <!-- Band timeframe override: empty = follow the dashboard-global choice,
         so the empty option's label echoes that value ("custom" when the
         global choice is custom; the client keeps it in sync — see
         applyTimeframeUI). Inside this template $ is the band node — the
         "sec" invocation rebinds it to its argument, so the band's own
         override is both .Timeframe and $.Timeframe; the dashboard-global
         value lives at $.Data.Timeframe. -->
    <select class="sec-tf" title="Section timeframe" aria-label="Timeframe for {{.Name}}" onchange="setSectionTimeframe(this)">
      {{$secTf := .Timeframe}}<option value=""{{if not $secTf}} selected{{end}}>→ {{if $.Data.Timeframe}}{{$.Data.Timeframe}}{{else}}1h{{end}}</option>
      {{range $tf := $.Data.Timeframes}}<option value="{{$tf}}"{{if eq $tf $secTf}} selected{{end}}>{{$tf}}</option>{{end}}
    </select>
    <span class="sec-rule"></span>
    {{if not $.Data.Embed}}
    <!-- Edit-mode delete: removing a band removes its items with it; a band
         holding items asks first. Sits left of the collapse chevron and must
         not trip the header's collapse click target. -->
    <button type="button" class="sec-del edit-only" title="Delete section (and its items)" aria-label="Delete section {{.Name}}" onclick="deleteSection(event, this)">&#215;</button>
    {{end}}
    <svg class="sec-chev" viewBox="0 0 20 20" fill="currentColor" aria-hidden="true"><path fill-rule="evenodd" d="M14.77 12.79a.75.75 0 01-1.06-.02L10 8.832 6.29 12.77a.75.75 0 11-1.08-1.04l4.25-4.5a.75.75 0 011.08 0l4.25 4.5a.75.75 0 01.02 1.06z" clip-rule="evenodd"/></svg>
  </div>
  {{if not $.Data.Embed}}
  <div class="sec-rename edit-only">
    <input type="text" class="input sec-rename-input" placeholder="section name (optional)" value="{{.Name}}" maxlength="200" aria-label="Section name" onchange="renameSection(this)">
  </div>
  {{end}}
  <div class="sec-body">
    {{range .Items}}
    <div class="sec-block{{if .Size}} card-{{.Size}}{{end}}{{if ne .Kind "block"}} unit{{end}}" data-block="{{.ID}}" draggable="true">
      {{if and (not $.Data.Embed) .BlockActions}}
      <span class="block-actions edit-only">
        <select class="block-size block-cols" title="block width: chart-grid columns" aria-label="Block width" onchange="setBlockSize(this)">
          <option value="">auto</option>
          {{range $.Data.PanelCols}}<option value="{{.}}">{{.}}</option>{{end}}
        </select>
        <span class="block-size-x" aria-hidden="true">×</span>
        <select class="block-size block-rows" title="block height: 4rem grid rows" aria-label="Block height" onchange="setBlockSize(this)">
          <option value="">auto</option>
          {{range $.Data.PanelRows}}<option value="{{.}}">{{.}}</option>{{end}}
        </select>
      </span>
      {{end}}
      {{if eq .Kind "rt-memory"}}{{template "unit-rt-memory" $.Data}}
      {{else if eq .Kind "rt-cpu"}}{{template "unit-rt-cpu" $.Data}}
      {{else if eq .Kind "rt-goroutines"}}{{template "unit-rt-goroutines" $.Data}}
      {{else if eq .Kind "hist"}}{{template "unit-hist" .}}
      {{else if eq .Kind "ep"}}{{template "unit-ep" .}}
      {{else if eq .Kind "int-series"}}{{template "unit-int-series" $.Data}}
      {{else if eq .Kind "int-dropped"}}{{template "unit-int-dropped" $.Data}}
      {{else if eq .Kind "int-cap"}}{{template "unit-int-cap" $.Data}}
      {{else if eq .Kind "int-table"}}{{template "unit-int-table" $.Data}}
      {{else if eq .Kind "block"}}
        {{if eq .ID "hooks"}}{{template "block-hooks" $.Data}}
        {{else if eq .ID "all-metrics"}}{{template "block-all-metrics" $.Data}}
        {{end}}
      {{end}}
    </div>
    {{end}}
    {{range .Children}}{{template "sec" .}}{{end}}
  </div>
</section>
{{end}}

<!-- Add-chart modal (Alpine): lists all currently-available metrics by default,
     filtered live by the search box; refreshes whenever the modal opens.
     Chart type and size apply to the chart being added (empty = the server's
     per-kind default). -->
<div x-data="{
        get list(){
          this.$store.ui.add;                       // refresh on open
          var q = (this.$store.ui.name||'').toLowerCase();
          return metricNames().filter(function(n){ return n.toLowerCase().indexOf(q) >= 0; });
        }
     }"
     x-show="$store.ui.add" x-cloak
     class="modal-overlay" @keydown.escape.window="$store.ui.add=false"
     @click.self="$store.ui.add=false">
  <div class="modal modal-sm">
    <h3 class="modal-title">Add chart from metric</h3>
    <input type="text" placeholder="search metrics..." x-model="$store.ui.name" autofocus
           @keydown.enter="addChart()" class="input modal-search">
    <div class="form-cols">
      <div class="field">
        <label class="field-label" for="add-chart-type">Chart type</label>
        <select id="add-chart-type" class="input">
          <option value="line">line</option>
          <option value="bars">bars</option>
          <option value="gauge">gauge</option>
          <option value="big-number">big number</option>
        </select>
      </div>
      <div class="field">
        <label class="field-label" for="add-chart-section">Section</label>
        <!-- Options are the dashboard's current sections, filled client-side
             at open time; leaving it unselected appends the chart at the
             bottom of the default band. "new section" swaps to a name input:
             a committed name creates a fresh band at the bottom of the page
             for this chart; blurring it empty returns the button. -->
        <select id="add-chart-section" class="input" aria-label="Section">
          <option value="">—</option>
        </select>
        <div class="row-tight">
          <button type="button" id="new-section-btn" class="btn" onclick="startNewSection()">new section</button>
          <input type="text" id="new-section-input" class="input" placeholder="section name" maxlength="200" style="display:none" aria-label="New section name"
                 onkeydown="if (event.key === 'Enter') { event.preventDefault(); commitNewSection(true); }" onblur="commitNewSection(false)">
        </div>
      </div>
    </div>
    <div class="form-cols">
      <div class="field">
        <label class="field-label" for="add-chart-cols">Size</label>
        <!-- Paired width×height dropdowns; each leading entry ("auto")
             keeps the chart's per-kind default span. -->
        <div class="row-tight">
          <select id="add-chart-cols" class="input" title="chart width: columns of the 12-column grid" aria-label="Chart width">
            <option value="">auto</option>
            {{range .PanelCols}}<option value="{{.}}">{{.}}</option>{{end}}
          </select>
          <span class="pin-size-x" aria-hidden="true">×</span>
          <select id="add-chart-rows" class="input" title="chart height: 4rem grid rows" aria-label="Chart height">
            <option value="">auto</option>
            {{range .PanelRows}}<option value="{{.}}">{{.}}</option>{{end}}
          </select>
        </div>
      </div>
    </div>
    <div class="modal-list">
      <template x-for="m in list" :key="m">
        <button type="button" @click="$store.ui.name=m; addChart()" class="modal-item" x-text="m"></button>
      </template>
      <div x-show="list.length === 0" class="modal-empty">no matching metrics</div>
    </div>
    <div class="modal-footer">
      <button @click="$store.ui.add=false" class="btn">Cancel</button>
      <button @click="addChart()" class="btn-primary" :disabled="list.indexOf($store.ui.name || '') < 0">Add</button>
    </div>
  </div>
</div>

<!-- Add-alert modal (Alpine): step 1 = pick metric, step 2 = configure rule -->
{{if .AlertsEnabled}}
<div x-data="{
        get filteredMetrics(){
          var q = (this.$store.ui.alertSearch||'').toLowerCase();
          return (this.$store.ui.alertMetrics||[]).filter(function(m){
            return m.name.toLowerCase().indexOf(q) >= 0;
          });
        }
     }"
     x-show="$store.ui.alertModal" x-cloak
     class="modal-overlay"
     @keydown.escape.window="$store.ui.closeAlert()">
  <div class="modal modal-lg" @click.outside="$store.ui.closeAlert()">

    <!-- Step 1: Pick metric -->
    <template x-if="$store.ui.alertStep === 1">
      <div>
        <h3 class="modal-title">New Alert — select a metric</h3>
        <input type="text" placeholder="search metrics..." x-model="$store.ui.alertSearch" autofocus class="input">
        <div class="modal-list">
          <template x-for="m in filteredMetrics" :key="m.name">
            <button type="button" @click="$store.ui.selectMetric(m.name)" class="modal-item">
              <span x-text="m.name"></span>
              <span class="badge" x-text="m.type"></span>
            </button>
          </template>
          <div x-show="filteredMetrics.length === 0" class="modal-empty">no matching metrics</div>
        </div>
        <div class="modal-footer">
          <button @click="$store.ui.closeAlert()" class="btn">Cancel</button>
        </div>
      </div>
    </template>

    <!-- Step 2: Configure rule -->
    <template x-if="$store.ui.alertStep === 2">
      <div>
        <div class="row-tight form-row">
          <button @click="$store.ui.alertStep=1" class="modal-back">&larr; Back</button>
          <h3 class="modal-title">Configure Alert</h3>
          <span class="badge" x-text="$store.ui.alertMetric"></span>
        </div>
        <form @submit.prevent="$store.ui.submitAlert()">
          <div class="form-row">
            <label class="field-label">Name</label>
            <input type="text" x-model="$store.ui.alertForm.name" required placeholder="e.g. High Error Rate" class="input">
          </div>
          <div class="form-cols">
            <div class="field">
              <label class="field-label">Condition</label>
              <select x-model="$store.ui.alertForm.condition" class="input">
                <option value="gt">&gt; Greater than</option>
                <option value="gte">&ge; Greater or equal</option>
                <option value="lt">&lt; Less than</option>
                <option value="lte">&le; Less or equal</option>
                <option value="eq">= Equal</option>
              </select>
            </div>
            <div class="field field-narrow">
              <label class="field-label">Threshold</label>
              <input type="number" step="any" x-model.number="$store.ui.alertForm.threshold" required placeholder="0" class="input">
            </div>
          </div>
          <div class="form-row">
            <label class="field-label">Cooldown (number + ms|s|m|h, e.g. 5m)</label>
            <input type="text" x-model="$store.ui.alertForm.cooldown" pattern="[0-9]+(ms|s|m|h)" title="Duration: a number followed by ms, s, m, or h" placeholder="5m" class="input">
          </div>
          {{if .HasNotifier}}
          <hr class="form-sep">
          <p class="form-note">Email Notification (optional)</p>
          <div class="form-row">
            <label class="field-label">To (comma-separated)</label>
            <input type="text" x-model="$store.ui.alertForm.email_to" placeholder="team@example.com" class="input">
          </div>
          <div class="form-row" x-show="$store.ui.alertTemplates.length > 0">
            <label class="field-label">Format</label>
            <select x-model="$store.ui.alertForm.email_html" class="input">
              <option value="false">Text</option>
              <option value="true">HTML</option>
            </select>
          </div>
          <div class="form-row" x-show="$store.ui.alertForm.email_html === 'true' && $store.ui.alertTemplates.length > 0">
            <label class="field-label">Template</label>
            <select @change="$store.ui.applyTemplate($event.target.value)" class="input">
              <option value="">Custom (edit below)</option>
              <template x-for="t in $store.ui.alertTemplates" :key="t.id">
                <option :value="t.id" x-text="t.name"></option>
              </template>
            </select>
          </div>
          <div class="form-row">
            <label class="field-label">Subject</label>
            <input type="text" x-model="$store.ui.alertForm.email_subject" placeholder="Alert: {{"{{.RuleName}}"}}" class="input">
          </div>
          <div class="form-row">
            <label class="field-label">Body</label>
            <textarea x-model="$store.ui.alertForm.email_body" rows="4" placeholder="Custom alert message..." class="input"></textarea>
          </div>
          <details class="tpl-help" x-show="$store.ui.alertForm.email_html === 'true'">
            <summary>Available template variables</summary>
            <div class="tpl-vars">
              <div><span class="tpl-var-name">{{"{{.RuleName}}"}}</span> — rule name</div>
              <div><span class="tpl-var-name">{{"{{.Metric}}"}}</span> — metric name</div>
              <div><span class="tpl-var-name">{{"{{.Value}}"}}</span> — current value</div>
              <div><span class="tpl-var-name">{{"{{.Threshold}}"}}</span> — threshold</div>
              <div><span class="tpl-var-name">{{"{{.ConditionLabel}}"}}</span> — condition (&gt;, &lt;, &gt;=, &lt;=, ==)</div>
              <div><span class="tpl-var-name">{{"{{.FiredAt}}"}}</span> — timestamp</div>
              <div><span class="tpl-var-name">{{"{{.ProjectName}}"}}</span> — project name</div>
            </div>
          </details>
          {{end}}
          <div class="modal-footer">
            <button type="button" @click="$store.ui.closeAlert()" class="btn">Cancel</button>
            <button type="submit" class="btn-primary">Create Alert</button>
          </div>
        </form>
      </div>
    </template>

  </div>
</div>
{{end}}

<!-- Toast -->
<div id="app-toast" class="toast" aria-live="polite"></div>

</body>
</html>

{{define "unit-rt-memory"}}
<!-- Memory Overview chart unit: sys / heap-in-use / alloc bytes on the left
     axis, heap objects on the right. Fetches with the band's effective
     timeframe (band header selector, else the dashboard-global one). -->
<div x-data="rtMemoryChart()" x-cloak class="card card-grab rt-card">
  <div class="card-sub">
    <span class="card-name">Memory Overview</span>
    <div class="row-tight meta">
      <span>sys: <span x-text="fmtBytes(currentSysBytes)"></span></span>
      <span>heap: <span x-text="fmtBytes(currentHeapInuse)"></span></span>
      <span>alloc: <span x-text="fmtBytes(currentMem)"></span></span>
      <span>obj: <span x-text="fmtCount(currentHeapObj)"></span></span>
    </div>
  </div>
  <canvas id="rt-mem" class="chart-canvas" height="100" role="img"
          aria-label="Memory overview time-series chart: sys, heap in use, and alloc bytes, with heap objects on the right axis"></canvas>
  <div class="chart-legend">
    <span class="legend-accent">sys bytes</span>
    <span class="legend-teal">heap inuse</span>
    <span class="legend-blue">alloc bytes</span>
    <span class="legend-amber">heap objects (right)</span>
  </div>
</div>
{{end}}

{{define "unit-rt-cpu"}}
<!-- CPU Usage chart unit: cpu percent with goroutines overlaid on the right
     axis. Fetches with the band's effective timeframe. -->
<div x-data="rtCpuChart()" x-cloak class="card card-grab rt-card">
  <div class="card-sub">
    <span class="card-name">CPU Usage</span>
    <span class="card-name" x-text="cpuPct.toFixed(1) + '%'"></span>
  </div>
  <canvas id="rt-cpu" class="chart-canvas" height="120" role="img"
          aria-label="CPU usage time-series chart with goroutines on the right axis"></canvas>
  <div class="chart-legend">
    <span>cpu %</span><span>goroutines (right)</span>
  </div>
</div>
{{end}}

{{define "unit-rt-goroutines"}}
<!-- App Goroutines chart unit. Fetches with the band's effective timeframe. -->
<div x-data="rtGoroChart()" x-cloak class="card card-grab rt-card">
  <div class="card-sub">
    <span class="card-name">App Goroutines</span>
    <span class="card-name" x-text="currentGoro"></span>
  </div>
  <canvas id="rt-goro" class="chart-canvas" height="120" role="img"
          aria-label="Goroutines time-series chart"></canvas>
</div>
{{end}}

{{define "unit-hist"}}
<!-- One histogram metric's bucket-distribution-over-time chart unit. The
     legend bounds render server-side from the snapshot; histUnit() colors
     them with the shared bucket palette and draws the stacked area. -->
<div x-data="histUnit()" data-name="{{.HistName}}" x-cloak class="card card-static">
  <div class="card-sub">
    <span class="card-name card-name-accent">{{.HistName}}</span>
    <span class="card-name">{{.HistDesc}}</span>
  </div>
  <canvas id="hist-ts-{{.HistName}}" class="chart-canvas" height="150" role="img"
          aria-label="{{.HistName}} bucket distribution over time"></canvas>
  <div class="chart-legend-bucket">
    {{range .HistBounds}}<span>{{.}}</span>{{end}}
  </div>
</div>
{{end}}

{{define "unit-ep"}}
<!-- One endpoint's p50 / p95 / p99 latency chart unit. epUnit() polls the
     shared /metrics/endpoints payload and fills this unit's values; the
     unit's placement and size live in the section layout like every chart. -->
<div x-data="epUnit()" data-method="{{.EpMethod}}" data-path="{{.EpPath}}" class="card card-grab">
  <div class="card-head">
    <span class="badge badge-method" x-text="method"></span>
    <span class="card-name nowrap" x-text="path"></span>
  </div>
  <div class="ep-meta"><span x-text="d.count"></span> requests · avg <span x-text="fmt(d.avg)"></span>s</div>
  <div class="ep-chart">
    <template x-for="p in [{k:'p50',v:d.p50,c:'ep-bar-p50'},{k:'p95',v:d.p95,c:'ep-bar-p95'},{k:'p99',v:d.p99,c:'ep-bar-p99'}]" :key="p.k">
      <div class="ep-col">
        <div class="ep-col-bar" :class="p.c" :style="'height:'+h(p.v)+'%'"></div>
        <span class="ep-col-tip" x-text="fmt(p.v)+'s'"></span>
      </div>
    </template>
  </div>
  <div class="ep-legend">
    <span class="legend-accent">p50</span><span class="legend-amber">p95</span><span class="legend-rose">p99</span>
  </div>
</div>
{{end}}

{{define "block-hooks"}}
<!-- Hooks: webhook and lifecycle hook metrics. Values refresh via the JSON
     card poller (pollCards); HTMX swaps run only for structural edits. -->
<div x-data="hooksSection()">
  <div id="hooks">
    {{template "cards" $.HookCards}}
  </div>
</div>
{{end}}

{{define "block-all-metrics"}}
<div>
  <div id="charts">
    {{template "cards" $.Cards}}
  </div>
</div>
{{end}}

{{define "unit-int-series"}}
<!-- Total Series cardinality stat unit. -->
<div x-data="cardinalityStat('series')" x-cloak class="stat-tile">
  <div class="stat-label">Total Series</div>
  <div class="stat-value" x-text="totalSeries"></div>
  <div class="stat-sub">across <span x-text="metricCount"></span> metrics</div>
</div>
{{end}}

{{define "unit-int-dropped"}}
<!-- Total Dropped cardinality stat unit: samples rejected by the guard. -->
<div x-data="cardinalityStat('dropped')" x-cloak class="stat-tile">
  <div class="stat-label">Total Dropped</div>
  <div class="stat-value" :class="totalDropped > 0 ? 'stat-value-warn' : 'stat-value-ok'" x-text="totalDropped"></div>
  <div class="stat-sub">samples rejected by guard</div>
</div>
{{end}}

{{define "unit-int-cap"}}
<!-- Series Cap stat unit: the configured per-metric label cap. -->
<div x-data="cardinalityCap({{$.MaxLabelSeries}})" x-cloak class="stat-tile">
  <div class="stat-label">Series Cap</div>
  <div class="stat-value" x-text="maxSeries === 0 ? '∞' : maxSeries"></div>
  <div class="stat-sub">per metric (<span x-text="maxSeries === 0 ? 'unlimited' : 'configured'"></span>)</div>
</div>
{{end}}

{{define "unit-int-table"}}
<!-- Per-metric cardinality table unit: one row per metric with its series
     count, cap, dropped samples, and a usage meter. -->
<div x-data="cardinalityPanel({{$.MaxLabelSeries}})" x-cloak>
  <div class="data-card">
    <div class="data-card-head">
      <span class="meta">Per-Metric Cardinality</span>
      <span class="meta-faint" x-text="metrics.length + ' metrics'"></span>
    </div>
    <div class="table-scroll">
      <table class="data-table data-table-dashboard">
        <thead>
          <tr>
            <th>Metric</th>
            <th class="cell-num">Series</th>
            <th class="cell-num">Cap</th>
            <th class="cell-num">Dropped</th>
            <th>Usage</th>
          </tr>
        </thead>
        <tbody>
          <template x-for="m in metrics" :key="m.metric_name">
            <tr>
              <td class="cell-mono" x-text="m.metric_name"></td>
              <td class="cell-num" x-text="m.series"></td>
              <td class="cell-dim" x-text="m.max_series === 0 ? '∞' : m.max_series"></td>
              <td class="cell-dim" :class="m.dropped > 0 ? 'cell-danger' : ''" x-text="m.dropped"></td>
              <td>
                <div class="meter">
                  <div class="meter-fill"
                       :class="usagePct(m) >= 90 ? 'meter-full' : usagePct(m) >= 70 ? 'meter-warn' : 'meter-ok'"
                       :style="'width:' + Math.min(100, usagePct(m)) + '%'"></div>
                </div>
              </td>
            </tr>
          </template>
          <tr x-show="metrics.length === 0">
            <td colspan="5" class="cell-empty">No cardinality data yet.</td>
          </tr>
        </tbody>
      </table>
    </div>
  </div>
</div>
{{end}}
`

// The card grid, shared by the All Metrics section, the Hooks section, and
// the HTMX fragment endpoints. Ranges over a []metricCard slice. Each card's
// body branches on its effective View; Size adds a grid-span preset class.
const cardsSrc = `{{define "cards"}}
{{if not .}}
<div class="empty-inline">No metrics recorded yet.</div>
{{end}}
<div class="grid grid-charts">
{{range .}}
<div data-metric="{{.Snapshot.Name}}" draggable="true"
     class="card card-grab{{if .Size}} card-{{.Size}}{{end}}">
  <div>
    <div class="card-head">
      <span class="badge badge-{{.BadgeTone}}">{{.Badge}}</span>
      <span class="card-name nowrap">{{.Snapshot.Name}}</span>
      <span class="move-btns edit-only">
        <select class="card-size card-cols" title="card width: chart-grid columns" aria-label="Card width" onchange="setCardSize(this)">
          <option value="">auto</option>
        </select>
        <span class="card-size-x" aria-hidden="true">×</span>
        <select class="card-size card-rows" title="card height: 4rem grid rows" aria-label="Card height" onchange="setCardSize(this)">
          <option value="">auto</option>
        </select>
      </span>
    </div>
    <p class="card-desc">{{or .Snapshot.Description "—"}}</p>
  </div>

  {{if eq .View "http"}}
  <div>
    <!-- HTTP request status column chart -->
    <div class="http-chart">
      {{range .HTTPColumns}}
      <div class="http-col">
        <div class="http-col-bar tone-{{.Tone}}" style="height:{{.HeightPct}}%"></div>
        <span class="http-col-label">{{.Label}}</span>
        <span class="http-col-value">{{.DisplayValue}}</span>
      </div>
      {{end}}
    </div>
    <div class="row-tight http-toggle">
      <button type="button" class="pill{{if ne .HTTPView "totals"}} active{{end}}" onclick="setHTTPView('breakdown')">breakdown</button>
      <button type="button" class="pill{{if eq .HTTPView "totals"}} active{{end}}" onclick="setHTTPView('totals')">totals</button>
    </div>
  </div>
  {{else if eq .View "bars"}}
  <!-- histogram: CSS flexbox bar chart -->
  <div>
    <div class="bar-chart">
      {{range .Bars}}
      {{if .Zero}}
      <!-- empty bucket: hollow baseline tick, no implied data -->
      <div class="bar bar-zero">
        <div class="bar-tip">{{.Label}}</div>
      </div>
      {{else}}
      <div class="bar bar-histogram" style="height:{{.HeightPct}}%">
        <div class="bar-tip">{{.Label}}</div>
      </div>
      {{end}}
      {{end}}
    </div>
    <div class="bar-axis">
      {{range .Bars}}<span>{{.Axis}}</span>{{end}}
    </div>
    <div class="bar-stats">
      <span>count <span>{{.Snapshot.Count}}</span></span>
      <span>sum <span>{{fmt .Snapshot.Sum}}s</span></span>
      <span>avg <span>{{fmt .Snapshot.Avg}}s</span></span>
    </div>
  </div>
  {{else if eq .View "gauge"}}
  <!-- gauge: neutral semi-circle dial (no danger/safe zones — which side is
       "dangerous" depends on the metric, and a hard-coded split lies) -->
  <div>
    <div class="gauge">
      <div class="gauge-dial-box">
        <svg viewBox="0 0 100 50" class="gauge-dial" role="img" aria-label="{{.Snapshot.Name}} gauge: {{.DisplayValue}} on a scale from {{fmt .MinValue}} to {{fmt .MaxValue}}">
          {{if eq .Snapshot.GaugeDir "red_to_green"}}
          <!-- higher is better: red at the low end, green at the high end -->
          <defs>
            <linearGradient id="gauge-grad-red-to-green" x1="0" y1="0" x2="1" y2="0">
              <stop offset="0" stop-color="#f43f5e"/><stop offset="0.5" stop-color="#f59e0b"/><stop offset="1" stop-color="#34d399"/>
            </linearGradient>
          </defs>
          {{else}}
          <!-- default (green_to_red): utilization semantics — low values safe, high values dangerous -->
          <defs>
            <linearGradient id="gauge-grad-green-to-red" x1="0" y1="0" x2="1" y2="0">
              <stop offset="0" stop-color="#34d399"/><stop offset="0.5" stop-color="#f59e0b"/><stop offset="1" stop-color="#f43f5e"/>
            </linearGradient>
          </defs>
          {{end}}
          <path class="gauge-track{{if .Snapshot.GaugeDir}} gauge-track-{{.Snapshot.GaugeDir}}{{end}}" d="M 10 50 A 40 40 0 0 1 90 50" fill="none" stroke-width="8"/>
          <line class="gauge-needle" x1="50" y1="50" x2="50" y2="8" stroke-width="4" stroke-linecap="round" transform="rotate({{.NeedleDeg}} 50 50)"/>
          <circle class="gauge-hub" cx="50" cy="50" r="4"/>
        </svg>
      </div>
      <div class="gauge-scale-row" aria-hidden="true"><span>{{fmt .MinValue}}</span><span>{{fmt .MaxValue}}</span></div>
      <div class="gauge-value-row">
        <span class="metric-value">{{.DisplayValue}}</span>
        <span class="gauge-scale-of">/ {{fmt .MaxValue}}</span>
        {{if .Unit}}<span class="metric-unit">{{.Unit}}</span>{{end}}
      </div>
    </div>
    {{if .Snapshot.LabelValues}}
    <div class="labels-row">
      {{range .Snapshot.LabelValues}}<span class="chip">{{.Name}}={{.Value}}</span>{{end}}
    </div>
    {{end}}
  </div>
  {{else if eq .View "line"}}
  <!-- line: current value plus a time-series canvas drawn client-side from
       /metrics/history (see drawLineCharts); the value keeps the card legible
       before the first draw. -->
  <div>
    <div class="metric-value-row">
      <span class="metric-value">{{.DisplayValue}}</span>
      {{if .Unit}}<span class="metric-unit">{{.Unit}}</span>{{end}}
    </div>
    <canvas class="chart-canvas" data-history="{{.Snapshot.Name}}" height="120" role="img"
            aria-label="{{.Snapshot.Name}} time-series, last hour"></canvas>
    {{if .Snapshot.LabelValues}}
    <div class="labels-row">
      {{range .Snapshot.LabelValues}}<span class="chip">{{.Name}}={{.Value}}</span>{{end}}
    </div>
    {{end}}
  </div>
  {{else}}
  <!-- counter/gauge: number display -->
  <div>
    <div class="metric-value-row">
      <span class="metric-value">{{.DisplayValue}}</span>
      {{if .Unit}}<span class="metric-unit">{{.Unit}}</span>{{end}}
    </div>
    {{if .Snapshot.LabelValues}}
    <div class="labels-row">
      {{range .Snapshot.LabelValues}}<span class="chip">{{.Name}}={{.Value}}</span>{{end}}
    </div>
    {{end}}
  </div>
  {{end}}
</div>
{{end}}
</div>
{{end}}`

var (
	dashboardTpl = template.Must(template.New("dashboard").Funcs(tmplFuncs).Parse(dashboardSrc + cardsSrc))
	chartsTpl    = template.Must(template.New("cards").Funcs(tmplFuncs).Parse(cardsSrc))
)
