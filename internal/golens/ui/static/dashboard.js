// GoLens dashboard page script. Server-rendered values (poll interval,
// notifier flag) arrive via window.GoLensConfig, set by an inline bootstrap
// before this file loads. Shared helpers live in common.js.
'use strict';

var GoLensConfig = window.GoLensConfig || {};
var POLL_MS = GoLensConfig.pollMs || 5000;
var HAS_NOTIFIER = !!GoLensConfig.hasNotifier;

// --- Dashboard layout persistence -------------------------------------------
// The server-side document (/metrics/config) is the source of truth for
// pinned charts (with per-panel chart type / size), the HTTP card view, and
// section ordering; localStorage is only a write-through cache/fallback for
// when the server copy is unavailable (UI config disabled, read-only mount,
// failed PUT). golens.theme stays purely client-side (common.js).

function lsJSON(key) { try { return JSON.parse(localStorage.getItem(key) || '[]'); } catch (e) { return []; } }

// bootSections clones the server-rendered effective section list (same list
// that rendered the page's bands), so the client can boot and render even
// before /metrics/config answers.
function bootSections() {
  var s = GoLensConfig.sections;
  return (s && s.length) ? JSON.parse(JSON.stringify(s)) : [];
}

// Boot from the localStorage cache; when the server document loads it
// replaces this state (loadDash).
var dashCfg = {
  version: 1,
  panels: lsJSON('golens.charts').map(function (n) { return { id: n, metric: n }; }),
  order: { all_metrics: lsJSON('golens.order'), hooks: lsJSON('golens.hooksorder'), endpoints: lsJSON('golens.eporder') },
  http_card_view: localStorage.getItem('golens.httpview') || '',
  timeframe: localStorage.getItem('golens.timeframe') || '',
  sections: bootSections()
};
var dashRemote = false;

// Custom-start moment (unix seconds) behind the "custom" timeframe choice.
// Deliberately browser state, not part of the layout document: an absolute
// timestamp goes stale, so only the choice itself persists server-side.
var tfStartSec = parseInt(localStorage.getItem('golens.tfstart'), 10) || 0;

// dashHasOrder reports whether a config document carries any section order.
function dashHasOrder(d) { var o = d.order || {}; return !!((o.all_metrics || []).length || (o.hooks || []).length || (o.endpoints || []).length); }

// chartsToPanels re-derives the config's panel list from a chart-name list,
// preserving any per-panel config already saved for a metric.
function chartsToPanels(charts) {
  var byMetric = {};
  dashCfg.panels.forEach(function (p) { byMetric[p.metric] = p; });
  return charts.map(function (n) { return byMetric[n] || { id: n, metric: n }; });
}

// setHTTPView flips the HTTP status card's column set, persists it, and
// refreshes the card grid so the change is visible immediately. The column
// set is rendered server-side, so with the server copy unavailable the reload
// would re-render the old view and the toggle would never move — skip it and
// keep the pending view for the first-connect promotion instead.
function setHTTPView(view) {
  dashCfg.http_card_view = view;
  persistDash();
  if (dashRemote && window.htmx) htmx.ajax('GET', '/metrics/data', '#charts');
}

// Backoff state for the server-document PUT: dashRemote stays true on a
// failure (the server copy remains the source of truth) and the change is
// retried with doubling delay up to a 60s ceiling.
var dashRetryTimer = null;
var dashRetryMs = 0;

function persistDash() {
  // localStorage write-through cache first, so the layout survives even if
  // the server PUT fails.
  try {
    localStorage.setItem('golens.charts', JSON.stringify(dashCfg.panels.map(function (p) { return p.metric; })));
    localStorage.setItem('golens.order', JSON.stringify(dashCfg.order.all_metrics || []));
    localStorage.setItem('golens.hooksorder', JSON.stringify(dashCfg.order.hooks || []));
    localStorage.setItem('golens.eporder', JSON.stringify(dashCfg.order.endpoints || []));
    localStorage.setItem('golens.httpview', dashCfg.http_card_view || '');
    localStorage.setItem('golens.timeframe', dashCfg.timeframe || '');
  } catch (e) {}
  if (!dashRemote) return;
  fetchJSON('/metrics/config', {
    method: 'PUT',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify(dashCfg)
  }).then(function () {
    dashRetryMs = 0;
  }).catch(function () {
    if (!dashRetryMs) showToast('changes are local only — retrying');
    dashRetryMs = dashRetryMs ? Math.min(dashRetryMs * 2, 60000) : 2000;
    clearTimeout(dashRetryTimer);
    dashRetryTimer = setTimeout(persistDash, dashRetryMs);
  });
}

// --- timeframes -----------------------------------------------------------------
// One dashboard-global timeframe plus a per-band override. The effective
// timeframe for a chart is the nearest enclosing band with its own selection
// (so a nested child without one inherits its parent's override), else the
// global value; resolution happens client-side at fetch time, where every
// history consumer asks effectiveDuration() just before fetching. "custom"
// trades the relative window for a start moment (tfStartSec).

var TF_DEFAULT = '1h';

function tfForSection(id) {
  var secs = dashCfg.sections || [];
  for (var i = 0; i < secs.length; i++) if (secs[i].id === id) return secs[i].timeframe || '';
  return '';
}

function effectiveDuration(el) {
  var sec = el ? el.closest('[data-section]') : null;
  while (sec) {
    var tf = tfForSection(sec.getAttribute('data-section'));
    if (tf) return tf;
    sec = sec.parentElement ? sec.parentElement.closest('[data-section]') : null;
  }
  return dashCfg.timeframe || TF_DEFAULT;
}

// historyQS maps a timeframe choice onto /metrics/history query params:
// presets fetch ?duration=, custom fetches ?start= (unix seconds); the
// panel aggregation choice rides along as ?agg=. A custom choice with no
// stored moment (doc persisted elsewhere, fresh browser) keeps the default
// window rather than seeding "now" — an empty window tells the user less
// than the default; picking a moment in the picker activates it.
function historyQS(tf) {
  var qs = (tf === 'custom' && tfStartSec) ? 'start=' + tfStartSec
    : 'duration=' + (tf && tf !== 'custom' ? tf : TF_DEFAULT);
  if (panelAgg && panelAgg !== 'avg') qs += '&agg=' + panelAgg;
  return qs;
}

// --- aggregation -----------------------------------------------------------------
// One dashboard-wide roll-up selector (the header dropdown): each history
// window folds to one point value accordingly. Client-side view state, kept
// out of the layout document like the timeframe start moment.
var panelAgg = localStorage.getItem('golens.agg') || 'avg';

function setAgg(v) {
  panelAgg = v || 'avg';
  try { localStorage.setItem('golens.agg', panelAgg); } catch (e) {}
  // Every history consumer redraws under the new fold: clear each canvas's
  // zoom (its window was computed for the previous series) and redraw.
  document.querySelectorAll('canvas[data-history]').forEach(function (c) { c._zoom = null; });
  drawLineCharts();
  window.dispatchEvent(new Event('golens-tf'));
}

// applyTimeframeUI syncs the selector controls with the config document.
// Each band's empty ("follow global") option is labeled with the effective
// global reference, so the header reads "→ 1h" rather than the word "global".
function applyTimeframeUI() {
  var g = dashCfg.timeframe || TF_DEFAULT;
  var sel = document.getElementById('tf-global');
  if (sel) sel.value = g;
  document.querySelectorAll('[data-section]').forEach(function (sec) {
    var s = sec.querySelector('.sec-tf');
    if (!s) return;
    s.value = tfForSection(sec.getAttribute('data-section'));
    var empty = s.querySelector('option[value=""]');
    if (empty) empty.textContent = '→ ' + g;
  });
  var picker = document.getElementById('tf-start');
  if (picker) {
    picker.hidden = !(dashCfg.timeframe === 'custom' || (dashCfg.sections || []).some(function (s) { return s.timeframe === 'custom'; }));
    if (tfStartSec && !picker.value) picker.value = tfLocalInput(tfStartSec);
  }
}

// tfLocalInput formats unix seconds for the datetime-local picker (local time).
function tfLocalInput(sec) {
  var d = new Date(sec * 1000), p = function (x) { return (x < 10 ? '0' : '') + x; };
  return d.getFullYear() + '-' + p(d.getMonth() + 1) + '-' + p(d.getDate()) + 'T' + p(d.getHours()) + ':' + p(d.getMinutes());
}

// refreshTimeframes re-fetches every history consumer under the new
// resolution: the runtime/histogram components listen for golens-tf, the
// line-chart canvases redraw here.
function refreshTimeframes() {
  window.dispatchEvent(new Event('golens-tf'));
  drawLineCharts();
}

function setGlobalTimeframe(v) {
  dashCfg.timeframe = v;
  applyTimeframeSettle(v);
}

function setSectionTimeframe(sel) {
  var sec = sel.closest('[data-section]');
  if (!sec) return;
  var id = sec.getAttribute('data-section');
  var secs = dashCfg.sections || [];
  for (var i = 0; i < secs.length; i++) if (secs[i].id === id) { secs[i].timeframe = sel.value; break; }
  applyTimeframeSettle(sel.value);
}

function applyTimeframeSettle(v) {
  if (v === 'custom') ensureCustomStart();
  applyTimeframeUI();
  persistDash();
  refreshTimeframes();
}

// ensureCustomStart seeds the picker with "now" the first time a selector
// lands on custom, so ?start= always carries a value.
function ensureCustomStart() {
  if (!tfStartSec) tfStartSec = Math.floor(Date.now() / 1000);
  try { localStorage.setItem('golens.tfstart', String(tfStartSec)); } catch (e) {}
  var picker = document.getElementById('tf-start');
  if (picker && !picker.value) picker.value = tfLocalInput(tfStartSec);
}

// setCustomStart applies the picked moment; datetime-local values parse as
// local time.
function setCustomStart(v) {
  var t = v ? new Date(v).getTime() : NaN;
  if (isNaN(t)) return;
  tfStartSec = Math.floor(t / 1000);
  try { localStorage.setItem('golens.tfstart', String(tfStartSec)); } catch (e) {}
  refreshTimeframes();
}

// applyDash re-hydrates the UI from the current config document.
function applyDash() {
  if (window.Alpine && Alpine.store('ui')) {
    Alpine.store('ui').charts = dashCfg.panels.map(function (p) { return p.metric; });
  }
  applyTimeframeUI();
  sortCharts(); applyFilter(); renderPinned(); applyHookOrder();
}

// normalizeSections repairs a loaded document for the client: without
// sections (shouldn't happen — GET projects the effective list) fall back to
// the page's boot list; duplicate panel identities collapse (the client is
// metric-keyed end to end — the store, every chartsToPanels rebuild, and
// remove — and the PUT validator rejects duplicate metrics and ids, so a
// legacy document must be healed before it is ever re-PUT); and any panel
// not placed in a section lands in the my-charts band (or the last one), so
// a pin is never invisible.
function normalizeSections(d) {
  if (!d.sections || !d.sections.length) d.sections = bootSections();
  // Keep the last panel per metric (what the by-metric rebuild renders),
  // then collapse duplicate ids to the first. A dropped panel's id is
  // pruned from section items unless a kept panel still holds it, so the
  // healed document never references an unknown panel.
  var seenMetric = {}, kept = [], droppedIDs = {};
  for (var i = d.panels.length - 1; i >= 0; i--) {
    var p = d.panels[i];
    if (seenMetric[p.metric]) { droppedIDs[p.id] = true; continue; }
    seenMetric[p.metric] = true;
    kept.unshift(p);
  }
  var seenID = {};
  d.panels = kept.filter(function (p) {
    if (seenID[p.id]) { droppedIDs[p.id] = true; return false; }
    seenID[p.id] = true;
    return true;
  });
  d.panels.forEach(function (p) { delete droppedIDs[p.id]; });
  (d.sections || []).forEach(function (s) {
    if (s.items && s.items.length) s.items = s.items.filter(function (it) {
      var id = typeof it === 'string' ? it : it.id;
      return !droppedIDs[id];
    });
  });
  // A panel id may repeat across sections (multi-band copies) but never
  // twice within one band: the PUT validator rejects that and a rejected
  // PUT retries forever, so a hand-edited document is healed before it can
  // ever be re-PUT.
  (d.sections || []).forEach(function (s) {
    if (!s.items || !s.items.length) return;
    var seenItem = {};
    s.items = s.items.filter(function (it) {
      var id = typeof it === 'string' ? it : it.id;
      if (seenItem[id]) return false;
      seenItem[id] = true;
      return true;
    });
  });
  var placed = {};
  d.sections.forEach(function (s) { (s.items || []).forEach(function (it) { placed[typeof it === 'string' ? it : it.id] = true; }); });
  var host = null;
  d.sections.forEach(function (s) { if (s.id === 'my-charts') host = s; });
  if (!host) host = d.sections[d.sections.length - 1];
  d.panels.forEach(function (p) {
    if (!placed[p.id] && host) {
      if (!host.items) host.items = [];
      host.items.push(p.id);
      placed[p.id] = true;
    }
  });
}

// sanitizeLegacyPanels drops panels whose id is a reserved block or
// chart-unit id. Pre-section documents could legally pin a metric named e.g.
// "hooks", but the current PUT validator rejects such panel ids, so keeping
// them would brick persistence (every layout PUT 400s and retries forever).
// Section items with the same id need no cleanup: they resolve to the
// well-known block or unit, not to the dropped panel, on both the server and
// in renderPinned.
function sanitizeLegacyPanels(d) {
  var bad = d.panels.filter(function (p) { return RESERVED_BLOCK_IDS.indexOf(p.id) >= 0 || unitKindOf(p.id) !== ''; });
  if (!bad.length) return;
  d.panels = d.panels.filter(function (p) { return RESERVED_BLOCK_IDS.indexOf(p.id) < 0 && unitKindOf(p.id) === ''; });
  showToast('dropped pinned chart ' + bad.map(function (p) { return '"' + p.metric + '"'; }).join(', ') +
    ': reserved section ids cannot be pinned', 'error');
}

function loadDash() {
  fetchJSON('/metrics/config', { headers: { 'Accept': 'application/json' } })
    .then(function (d) {
      if (!d || d.version !== 1) return;
      if (!d.panels) d.panels = [];
      if (!d.order) d.order = { all_metrics: [], hooks: [], endpoints: [] };
      if (!d.http_card_view) d.http_card_view = '';
      if (!d.timeframe) d.timeframe = '';
      // First connect against an empty server doc: promote the localStorage
      // layout (still in dashCfg) so existing pins, section orderings, and the
      // HTTP card view are migrated, even when only orderings exist.
      var promoted = !(d.panels.length || dashHasOrder(d)) && (dashCfg.panels.length || dashHasOrder(dashCfg));
      if (promoted) { d.panels = dashCfg.panels; d.order = dashCfg.order; d.http_card_view = dashCfg.http_card_view; d.timeframe = dashCfg.timeframe; }
      sanitizeLegacyPanels(d);
      normalizeSections(d);
      dashCfg = d;
      dashRemote = true;
      if (promoted || d.panels.length) persistDash();
      applyDash();
    })
    .catch(function () {}); // server copy unavailable: keep the localStorage boot state
}

// The add-chart modal's current chart-type/size selection, applied to the
// panel being added (a "default" axis left unset keeps the chart's per-kind
// default span; both axes set join into the canonical "WxH" span).
function addChartSelection() {
  var t = '', s = '';
  var ts = document.getElementById('add-chart-type');
  var cs = document.getElementById('add-chart-cols');
  var rs = document.getElementById('add-chart-rows');
  if (ts) t = ts.value;
  if (cs && rs && cs.value && rs.value) s = cs.value + 'x' + rs.value;
  return { chartType: t, size: s };
}

document.addEventListener('alpine:init', function () {
  Alpine.store('ui', {
    // `add` is the add-chart modal's open flag; `pin` adds a panel, placed
    // into the section the modal names: newSection (a fresh band name,
    // created at the bottom of the page) wins, else section (an existing
    // band id), else placePanel's default-band bottom. Separate names on
    // purpose: one object key cannot be both, and the old single-key
    // version left the modal open on load and made addChart() throw.
    add: false,
    name: '',
    charts: dashCfg.panels.map(function (p) { return p.metric; }),
    has: function (n) { return this.charts.indexOf(n) >= 0; },
    pin: function (n, section, newSection) {
      if (!n) return;
      // A panel's id is its metric name, and a metric sharing a reserved
      // block or chart-unit id would make every layout PUT fail validation
      // — reject the pin instead of bricking persistence.
      if ((RESERVED_BLOCK_IDS.indexOf(n) >= 0 || unitKindOf(n) !== '') && !this.has(n)) {
        showToast('metric "' + n + '" is a reserved section id and cannot be pinned', 'error');
        return;
      }
      if (!this.has(n)) {
        this.charts.push(n);
        dashCfg.panels = chartsToPanels(this.charts);
        var sel = addChartSelection();
        for (var i = 0; i < dashCfg.panels.length; i++) {
          var p = dashCfg.panels[i];
          if (p.metric === n) {
            // Explicit reset: re-adding a metric takes the current modal
            // selection, dropping any config from a previous pin — chart
            // type and the metric's size (one size per metric, so the All
            // Metrics card follows too).
            p.chart_type = sel.chartType || undefined;
            p.size = sel.size || undefined;
            setMetricSize(n, sel.size);
            // The modal's section choice names the band; unknown ids (a
            // section deleted while the modal sat open) fall back to the
            // default-band bottom. A new-section name creates a fresh band
            // at the bottom of the page for this chart alone.
            var sec = null;
            if (section) {
              (dashCfg.sections || []).forEach(function (s) {
                if (s.id === section) sec = s;
              });
            }
            if (newSection) {
              var id = 'sec-' + Date.now();
              dashCfg.sections.push({ id: id, name: newSection, items: [p.id] });
              ensureSectionDom(id, newSection);
            } else if (sec) {
              if (!sec.items) sec.items = [];
              sec.items.push(p.id);
            } else {
              placePanel(p.id);
            }
          }
        }
        persistDash();
        renderPinned();
        return;
      }
      // Already pinned: another placement of the same panel. Copies render
      // from one metric pipeline and share the panel's config — only the
      // document gains an item.
      var id = null;
      dashCfg.panels.forEach(function (p) { if (p.metric === n) id = p.id; });
      if (id && placePanel(id)) {
        persistDash();
        renderPinned();
        return;
      }
      showToast('chart "' + n + '" is already placed in every band', 'error');
    },
    remove: function (n) {
      var id = null;
      dashCfg.panels.forEach(function (p) { if (p.metric === n) id = p.id; });
      this.charts = this.charts.filter(function (x) { return x !== n; });
      dashCfg.panels = chartsToPanels(this.charts);
      if (id) unplacePanel(id);
      persistDash();
      renderPinned();
    },

    // Alert modal state
    alertModal: false,
    alertStep: 1,
    alertMetric: '',
    alertSearch: '',
    alertMetrics: [],
    alertTemplates: [],
    alertForm: { name: '', condition: 'gt', threshold: 0, cooldown: '5m', email_to: '', email_subject: '', email_body: '', email_html: 'false' },

    openAlert: function () {
      this.alertStep = 1;
      this.alertMetric = '';
      this.alertSearch = '';
      this.alertForm = { name: '', condition: 'gt', threshold: 0, cooldown: '5m', email_to: '', email_subject: '', email_body: '', email_html: 'false' };
      var self = this;
      fetchJSON('/metrics/data', { headers: { 'Accept': 'application/json' } })
        .then(function (d) { self.alertMetrics = (d || []).map(function (s) { return { name: s.name, type: s.type }; }); })
        .catch(function () {});
      fetchJSON('/metrics/alerts/templates', { headers: { 'Accept': 'application/json' } })
        .then(function (d) { self.alertTemplates = d || []; })
        .catch(function () { self.alertTemplates = []; });
      this.alertModal = true;
    },

    applyTemplate: function (id) {
      if (!id) return;
      var t = this.alertTemplates.find(function (x) { return x.id === id; });
      if (t) {
        this.alertForm.email_subject = t.subject;
        this.alertForm.email_body = t.body;
      }
    },

    selectMetric: function (name) {
      this.alertMetric = name;
      this.alertForm.name = name + ' alert';
      this.alertStep = 2;
    },

    closeAlert: function () {
      this.alertModal = false;
      this.alertStep = 1;
    },

    submitAlert: function () {
      var body = {
        name: this.alertForm.name,
        metric: this.alertMetric,
        condition: this.alertForm.condition,
        threshold: this.alertForm.threshold,
        cooldown: this.alertForm.cooldown,
        enabled: true
      };
      if (HAS_NOTIFIER) {
        body.email_to = this.alertForm.email_to ? this.alertForm.email_to.split(',').map(function (s) { return s.trim(); }).filter(Boolean) : [];
        body.email_subject = this.alertForm.email_subject;
        body.email_body = this.alertForm.email_body;
        body.email_html = this.alertForm.email_html === 'true';
      }
      var self = this;
      postJSON('/metrics/alerts/rules', body)
        .then(function () {
          self.closeAlert();
          showToast('Alert created for ' + self.alertMetric, 'success');
        })
        .catch(function (e) { showToast(e.message || 'Failed to create alert'); });
    }
  });
});

// open modal from the header button — always start from a clean state
var mo = new MutationObserver(function () {
  if (document.body.dataset.add === '1') {
    var ui = Alpine.store('ui');
    ui.name = '';        // clear any previous search/selection
    ui.add = true;       // open
    resetNewSection();
    populateSectionOptions();
    delete document.body.dataset.add;
  }
});
mo.observe(document.body, { attributes: true, attributeFilter: ['data-add'] });

// populateSectionOptions fills the add-chart modal's section dropdown with
// the dashboard's current sections (named bands label with their name).
// Leaving it unselected adds the chart at the bottom of the default band
// (placePanel's own choice) — no section forced.
function populateSectionOptions() {
  var sel = document.getElementById('add-chart-section');
  if (!sel) return;
  var opts = ['<option value="">—</option>'];
  (dashCfg.sections || []).forEach(function (s) {
    opts.push('<option value="' + attrEsc(s.id) + '">' + attrEsc(s.name || s.id) + '</option>');
  });
  sel.innerHTML = opts.join('');
}

// --- new-section control ---------------------------------------------------------
// The "new section" button swaps to a focused text input; a committed name
// routes the chart being added into a fresh band created at the bottom of
// the page. Blurring an empty input returns the button.

var newSectionName = null;

function startNewSection() {
  var btn = document.getElementById('new-section-btn');
  var input = document.getElementById('new-section-input');
  if (!btn || !input) return;
  btn.style.display = 'none';
  input.style.display = '';
  input.focus();
}

// commitNewSection runs on Enter and on blur: a name commits (the dropdown
// steps aside — the new band wins), an empty input returns the button.
function commitNewSection(refocus) {
  var btn = document.getElementById('new-section-btn');
  var input = document.getElementById('new-section-input');
  if (!btn || !input) return;
  var name = input.value.trim();
  var secSel = document.getElementById('add-chart-section');
  if (!name) {
    newSectionName = null;
    input.style.display = 'none';
    btn.style.display = '';
    if (secSel) secSel.disabled = false;
    return;
  }
  newSectionName = name;
  if (secSel) { secSel.value = ''; secSel.disabled = true; }
  if (refocus) input.focus();
}

function resetNewSection() {
  newSectionName = null;
  var btn = document.getElementById('new-section-btn');
  var input = document.getElementById('new-section-input');
  if (btn) btn.style.display = '';
  if (input) { input.value = ''; input.style.display = 'none'; }
  var secSel = document.getElementById('add-chart-section');
  if (secSel) { secSel.value = ''; secSel.disabled = false; }
}

// ensureSectionDom builds the band markup for a client-created section (the
// server renders bands, but a band born in the modal has no markup yet) and
// appends it at the bottom of the page. Timeframe choices are cloned from
// an existing band so every band offers the same windows.
function ensureSectionDom(id, name) {
  if (document.querySelector('[data-section="' + cssEsc(id) + '"]')) return;
  var tf = document.querySelector('.sec-tf');
  var tfHtml = tf ? tf.innerHTML : '';
  var sec = document.createElement('section');
  sec.className = 'dash-section';
  sec.setAttribute('data-section', id);
  sec.setAttribute('data-name', name);
  sec.innerHTML =
    '<div class="sec-head" role="button" tabindex="0" aria-label="Toggle section">' +
    '<span class="sec-rule sec-rule-lead"></span>' +
    '<span class="sec-name"></span>' +
    '<select class="sec-tf" title="Section timeframe" aria-label="Timeframe" onchange="setSectionTimeframe(this)">' + tfHtml + '</select>' +
    '<span class="sec-rule"></span>' +
    '<button type="button" class="sec-del edit-only" title="Delete section (and its items)" aria-label="Delete section" onclick="deleteSection(event, this)">&#215;</button>' +
    '<svg class="sec-chev" viewBox="0 0 20 20" fill="currentColor" aria-hidden="true"><path fill-rule="evenodd" d="M14.77 12.79a.75.75 0 01-1.06-.02L10 8.832 6.29 12.77a.75.75 0 11-1.08-1.04l4.25-4.5a.75.75 0 011.08 0l4.25 4.5a.75.75 0 01.02 1.06z" clip-rule="evenodd"/></svg>' +
    '</div>' +
    '<div class="sec-rename edit-only"><input type="text" class="input sec-rename-input" placeholder="section name (optional)" maxlength="200" aria-label="Section name" onchange="renameSection(this)"></div>' +
    '<div class="sec-body"></div>';
  sec.querySelector('.sec-name').textContent = name;
  var rename = sec.querySelector('.sec-rename-input');
  if (rename) rename.value = name;
  var main = document.querySelector('main');
  if (main) main.appendChild(sec);
  refreshSections();
}

// open alert modal from the header button
var moAlert = new MutationObserver(function () {
  if (document.body.dataset.alertAdd === '1') {
    Alpine.store('ui').openAlert();
    delete document.body.dataset.alertAdd;
  }
});
moAlert.observe(document.body, { attributes: true, attributeFilter: ['data-alert-add'] });

// Add the searched/selected metric as a pinned chart (no navigation). A
// partial or unknown name can never pin: an exact match with the rendered
// list is required, otherwise Enter falls back to the first filtered match.
// The modal's section dropdown names the band the chart lands in; unselected
// appends it at the bottom of the default band.
function addChart() {
  var st = Alpine.store('ui');
  var q = (st.name || '').toLowerCase();
  var list = metricNames().filter(function (n) { return n.toLowerCase().indexOf(q) >= 0; });
  var n = list.indexOf(st.name) >= 0 ? st.name : list[0];
  st.add = false;
  var section = '';
  var secSel = document.getElementById('add-chart-section');
  if (secSel && !secSel.disabled) section = secSel.value || '';
  var newSection = newSectionName || '';
  if (n) st.pin(n, section, newSection);
  // Consume the new-section state: the band exists now, the control returns
  // to its button for the next open.
  newSectionName = null;
  var nsInput = document.getElementById('new-section-input');
  var nsBtn = document.getElementById('new-section-btn');
  if (nsInput) { nsInput.value = ''; nsInput.style.display = 'none'; }
  if (nsBtn) nsBtn.style.display = '';
  if (secSel) secSel.disabled = false;
  st.name = '';
}

function saveOrder(o) { dashCfg.order.all_metrics = o; persistDash(); }

// Reordering is drag-only in edit mode: the All Metrics / Hooks grids drag
// inside their band (persisting the metric order), blocks, chart units, and
// pinned slots drag across bands (persisting the section layout). No move
// buttons — the arrow pairs crossed band boundaries in ways that read as
// broken and duplicated the drag gesture.

// Pinning happens through the add-chart modal (Alpine.store('ui').pin);
// cards carry no per-card pin button.

function metricNames() {
  return Array.from(document.querySelectorAll('#charts [data-metric]')).map(function (el) { return el.dataset.metric; });
}

function cssEsc(s) { return (window.CSS && CSS.escape) ? CSS.escape(s) : s.replace(/["\\]/g, '\\$&'); }

// --- sections: pinned panels, collapse, edit mode ------------------------------
// Sections place fixed blocks and pinned panels into horizontal bands. The
// server renders the bands and their blocks; pinned panels are client-rendered
// slots reconciled into the bands from dashCfg.sections. Edit mode (localStorage,
// so it survives reloads) gates every drag/move/pin/rename/size affordance.
// Collapse state per section id lives in localStorage only, never in the doc.

// RESERVED_BLOCK_IDS mirrors the server's reserved item ids (well-known
// blocks and chart units — see validateDashboardSections); pin() refuses
// metrics with these names.
var RESERVED_BLOCK_IDS = ['runtime-health', 'histogram', 'hooks', 'all-metrics', 'endpoint-latency', 'internals', 'rt-memory', 'rt-cpu', 'rt-goroutines', 'int-series', 'int-dropped', 'int-cap', 'int-table'];

// unitKindOf classifies a chart-unit id the way the server does: a runtime
// or internals unit id, "hist" for a histogram-metric unit, "ep" for an
// endpoint unit, "" for everything else (blocks, panel ids).
function unitKindOf(id) {
  if (id === 'rt-memory' || id === 'rt-cpu' || id === 'rt-goroutines') return id;
  if (id === 'int-series' || id === 'int-dropped' || id === 'int-cap' || id === 'int-table') return id;
  if (/^hist:.+/.test(id)) return 'hist';
  if (/^ep:.+/.test(id)) return 'ep';
  return '';
}

// PANEL_COLS/PANEL_ROWS are the two axes of the stepped width×height
// chart-grid vocabulary (width of 12 columns, height in 4rem row units) —
// the same set the server's size validation and the add-chart modal's single
// dropdowns accept. A size renders as the card-<cols>x<rows> span class;
// anything else (legacy sm/md/lg, unknown) falls back to the default 4×4
// cell.
var PANEL_COLS = ['2', '4', '6', '8', '10', '12'];
var PANEL_ROWS = ['2', '4', '6', '8', '10', '12'];

// validPanelSize reports whether s is a canonical "WxH" span with both axes
// in the vocabulary.
function validPanelSize(s) {
  if (!s) return false;
  var i = s.indexOf('x');
  if (i < 0) return false;
  return PANEL_COLS.indexOf(s.slice(0, i)) >= 0 && PANEL_ROWS.indexOf(s.slice(i + 1)) >= 0;
}

// placementCount counts a panel id's placements across all bands.
function placementCount(id) {
  var n = 0;
  (dashCfg.sections || []).forEach(function (s) { (s.items || []).forEach(function (x) { if ((typeof x === 'string' ? x : x.id) === id) n++; }); });
  return n;
}

function panelByID(id) {
  for (var i = 0; i < dashCfg.panels.length; i++) {
    if (dashCfg.panels[i].id === id) return dashCfg.panels[i];
  }
  return null;
}

// sectionForPanels returns the band new pins land in: the my-charts band when
// the layout has one (the default layout does), else the last band.
function sectionForPanels() {
  var secs = dashCfg.sections;
  for (var i = 0; i < secs.length; i++) if (secs[i].id === 'my-charts') return secs[i];
  if (secs.length) return secs[secs.length - 1];
  var s = { id: 'my-charts', items: [] };
  secs.push(s);
  return s;
}

// placePanel adds one more placement of a panel: the my-charts band when it
// does not already show it, else the first band that does not — a panel may
// repeat across bands, never twice in one (the PUT validator rejects that,
// and a rejected PUT retries forever). Returns false when every band already
// shows the panel and no placement is possible.
function placePanel(id) {
  var s = sectionForPanels();
  if (!s) return false;
  if (!s.items) s.items = [];
  if (s.items.some(function (x) { return (typeof x === 'string' ? x : x.id) === id; })) {
    s = null;
    for (var i = 0; i < dashCfg.sections.length && !s; i++) {
      if (!dashCfg.sections[i].items || dashCfg.sections[i].items.some(function (x) { return (typeof x === 'string' ? x : x.id) === id; })) continue;
      s = dashCfg.sections[i];
    }
    if (!s) return false;
    if (!s.items) s.items = [];
  }
  s.items.push(id);
  return true;
}

function unplacePanel(id) {
  dashCfg.sections.forEach(function (s) {
    if (s.items) s.items = s.items.filter(function (x) { return (typeof x === 'string' ? x : x.id) !== id; });
  });
}

// attrEsc makes a metric name safe inside a double-quoted HTML attribute
// (and inside the single-quoted JS strings the inline onclick handlers
// build, which the &#39; entity also covers).
function attrEsc(s) {
  return String(s).replace(/&/g, '&amp;').replace(/"/g, '&quot;').replace(/</g, '&lt;').replace(/'/g, '&#39;');
}

// makeSlot builds a pinned-panel slot: actions row (edit mode only) and the
// body renderPinned fills by cloning the server-rendered card.
function makeSlot(p) {
  var slot = document.createElement('div');
  slot.className = 'pin-slot card card-grab';
  slot.setAttribute('data-pin-id', p.id);
  slot.setAttribute('data-pin', p.metric);
  slot.setAttribute('draggable', 'true');
  var label = attrEsc(p.metric);
  slot.innerHTML =
    '<div class="pin-actions edit-only">' +
    '<select class="pin-size pin-cols" title="panel width: chart-grid columns" aria-label="Panel width" onchange="setPanelSize(this)">' +
    '<option value="">auto</option>' +
    PANEL_COLS.map(function (c) { return '<option value="' + c + '">' + c + '</option>'; }).join('') +
    '</select>' +
    '<span class="pin-size-x" aria-hidden="true">×</span>' +
    '<select class="pin-size pin-rows" title="panel height: 4rem grid rows" aria-label="Panel height" onchange="setPanelSize(this)">' +
    '<option value="">auto</option>' +
    PANEL_ROWS.map(function (r) { return '<option value="' + r + '">' + r + '</option>'; }).join('') +
    '</select>' +
    '<button type="button" class="pin-remove" title="remove" aria-label="Remove ' + label + '" onclick="unpinSlot(this)">&times;</button>' +
    '<select class="pin-size pin-add-series" title="overlay another metric on this panel" aria-label="Add series" onchange="addPanelSeries(this)">' +
    '<option value="">+ series</option>' +
    '</select>' +
    '</div>' +
    '<div class="pin-body"></div>';
  if (validPanelSize(p.size)) {
    var i = p.size.indexOf('x');
    var cols = slot.querySelector('.pin-cols');
    var rows = slot.querySelector('.pin-rows');
    if (cols) cols.value = p.size.slice(0, i);
    if (rows) rows.value = p.size.slice(i + 1);
  }
  return slot;
}

// populateSeriesOptions fills every panel's "+ series" dropdown with the
// metrics not already on that panel (called after each swap like the other
// option population passes).
function populateSeriesOptions() {
  var names = metricNames();
  document.querySelectorAll('.pin-slot').forEach(function (slot) {
    var sel = slot.querySelector('.pin-add-series');
    if (!sel) return;
    var panel = dashCfg.panels.find(function (p) { return p.metric === slot.getAttribute('data-pin'); });
    var have = seriesNamesFor(panel);
    var opts = '<option value="">+ series</option>';
    names.forEach(function (n) {
      if (have.indexOf(n) < 0) opts += '<option value="' + attrEsc(n) + '">' + attrEsc(n) + '</option>';
    });
    // Rebuild only on change so an open dropdown is not disturbed mid-poll.
    if (sel.dataset.sig !== opts) { sel.innerHTML = opts; sel.dataset.sig = opts; sel.value = ''; }
  });
}

// addPanelSeries overlays another metric onto a pinned panel (edit mode):
// one chart, one more legend entry, and the pin-actions select returns to
// its placeholder.
function addPanelSeries(sel) {
  var m = sel.value;
  sel.value = '';
  if (!m || !editMode()) return;
  var slot = sel.closest('.pin-slot');
  var name = slot ? slot.getAttribute('data-pin') : '';
  var panel = dashCfg.panels.find(function (p) { return p.metric === name; });
  if (!panel) return;
  if (!panel.metrics) panel.metrics = [];
  if (panel.metrics.indexOf(m) >= 0 || m === panel.metric) return;
  panel.metrics.push(m);
  persistDash();
  renderPinned();
}

// removePanelSeries drops one overlaid series from a pinned panel.
function removePanelSeries(name, metric) {
  var panel = dashCfg.panels.find(function (p) { return p.metric === name; });
  if (!panel || !panel.metrics) return;
  panel.metrics = panel.metrics.filter(function (x) { return x !== metric; });
  persistDash();
  renderPinned();
}

// itemKey is a section body child's config item id (block id or panel id),
// with its optional per-item grid size read from data-size (blocks only;
// pin-slots carry size on the panel config itself).
function itemKey(el) {
  if (el.hasAttribute('data-block')) {
    var size = el.getAttribute('data-size') || '';
    return { id: el.getAttribute('data-block'), size: size };
  }
  return { id: el.getAttribute('data-pin-id'), size: '' };
}

// sectionItemsIn lists a section body child's config item ids (block ids or
// panel ids). The body is the section's own — the first .sec-body in document
// order, since nested bands live inside it — so items of nested child bands
// stay theirs, never the ancestors'.
function sectionItemsIn(sec) {
  var body = sec.querySelector('.sec-body');
  if (!body) return [];
  return Array.from(body.children)
    .filter(function (el) { return el.matches('[data-block], .pin-slot'); })
    .map(itemKey);
}

// renderPinned reconciles the section bodies with dashCfg.sections (creating
// and placing panel slots, restoring block/panel order), then fills each
// slot by cloning its server-rendered card from #charts. Identical HTML is
// skipped so a poll that changed nothing doesn't destroy hover tooltips or
// an in-progress text selection.
function renderPinned() {
  var bodies = {};
  document.querySelectorAll('[data-section]').forEach(function (sec) {
    bodies[sec.getAttribute('data-section')] = sec.querySelector('.sec-body');
  });
  var blocks = {}, slots = {}, seen = {};
  document.querySelectorAll('.sec-body > [data-block]').forEach(function (b) { blocks[b.getAttribute('data-block')] = b; });
  // Slot identity is per placement: a panel id may occur once per band (the
  // same chart in several sections), so each id owns the list of its slot
  // nodes — the k-th occurrence reuses the k-th node, fresh occurrences
  // create fresh slots, and surplus nodes are removed below.
  document.querySelectorAll('.sec-body > .pin-slot').forEach(function (s) {
    var id = s.getAttribute('data-pin-id');
    (slots[id] = slots[id] || []).push(s);
  });
  (dashCfg.sections || []).forEach(function (s) {
    var body = bodies[s.id];
    if (!body) return;
    var nodes = [];
    (s.items || []).forEach(function (it) {
      var id = typeof it === 'string' ? it : it.id;
      var size = typeof it === 'string' ? '' : (it.size || '');
      var p = panelByID(id);
      if (p) {
        var list = slots[id] || (slots[id] = []);
        var k = seen[id] || 0;
        seen[id] = k + 1;
        if (!list[k]) list[k] = makeSlot(p);
        nodes.push(list[k]);
        return;
      }
      if (blocks[id]) {
        var b = blocks[id];
        if (size) b.setAttribute('data-size', size); else b.removeAttribute('data-size');
        nodes.push(b);
      }
    });
    // Nested child bands share the body grid and render after the band's own
    // items. Compare and rebuild against the item nodes only, inserting them
    // ahead of the first child band so a rebuild never reorders the bands.
    var nested = Array.from(body.children).filter(function (el) { return el.hasAttribute('data-section'); });
    var cur = Array.from(body.children).filter(function (el) { return el.matches('[data-block], .pin-slot'); });
    var same = cur.length === nodes.length && cur.every(function (el, i) { return el === nodes[i]; });
    if (!same) nodes.forEach(function (n) { body.insertBefore(n, nested[0] || null); });
  });
  Object.keys(slots).forEach(function (id) {
    var want = seen[id] || 0;
    slots[id].forEach(function (slot, i) {
      if (i >= want && slot.parentNode) slot.remove();
    });
  });
  document.querySelectorAll('.pin-slot').forEach(function (slot) {
    var name = slot.getAttribute('data-pin');
    slot.className = 'pin-slot card card-grab ' + pinSizeClass(name);
    var body = slot.querySelector('.pin-body');
    var card = document.querySelector('#charts [data-metric="' + cssEsc(name) + '"]');
    var panel = dashCfg.panels.find(function (p) { return p.metric === name; });
    if (!card) {
      // The pinned metric renders no card: unregistered (evicted or absent
      // after a restart). auto_expire drops the panel; anything else renders
      // a clean "no data" state — and folds into the zeroed band while the
      // collapse is on.
      if (panel && panel.auto_expire) {
        unpinMetric(name);
        return;
      }
      slot.classList.toggle('pin-zeroed', zeroedCollapsed());
      if (zeroedCollapsed()) {
        var zhtml = '<div class="zeroed-inline"><span class="zeroed-tag">zeroed</span>' + attrEsc(name) + '</div>';
        if (body.dataset.missing !== 'z') { body.innerHTML = zhtml; body.dataset.missing = 'z'; }
        return;
      }
      if (body.dataset.missing !== '1') {
        body.innerHTML = '<div class="pin-missing">no data</div>';
        body.dataset.missing = '1';
      }
      return;
    }
    delete body.dataset.missing;
    slot.classList.remove('pin-zeroed');
    var html = card.innerHTML;
    var seriesNames = seriesNamesFor(panel);
    if (seriesNames.length > 1) html = html + multiSeriesLegend(name, seriesNames);
    if (panel && (panel.unit || panel.scale || panel.warn_threshold !== undefined || panel.crit_threshold !== undefined)) {
      html = '<div class="pin-flags">' +
        (panel.unit ? '<span class="chip">' + attrEsc(panel.unit) + '</span>' : '') +
        (panel.scale === 'log' ? '<span class="chip">log</span>' : '') +
        (panel.warn_threshold !== undefined && panel.warn_threshold !== 0 ? '<span class="chip chip-warn">warn ' + panel.warn_threshold + '</span>' : '') +
        (panel.crit_threshold !== undefined && panel.crit_threshold !== 0 ? '<span class="chip chip-crit">crit ' + panel.crit_threshold + '</span>' : '') +
        '</div>' + html;
    }
    html = html + panelExportRow();
    if (body.innerHTML !== html) body.innerHTML = html;
    // Zeroed collapse: a panel whose snapshot exists but never recorded (a
    // zero counter or idle gauge) folds into the compact band too — the
    // poll patches it back open when the metric starts moving.
    if (zeroedCollapsed()) {
      var snapEl = slot.querySelector('.metric-value');
      var zeroed = !snapEl || parseFloat(snapEl.textContent) === 0;
      if (zeroed) {
        slot.classList.add('pin-zeroed');
        body.innerHTML = '<div class="zeroed-inline"><span class="zeroed-tag">zeroed</span>' + attrEsc(name) + '</div>';
        body.dataset.missing = 'z';
      }
    }
  });
  refreshSections();
  drawLineCharts();
}

// zeroedCollapsed reports the zeroed-panel collapse toggle (client-side view
// state, localStorage only — never persisted into the layout document).
function zeroedCollapsed() {
  try { return localStorage.getItem('golens.zeroed') === '1'; } catch (e) { return false; }
}

function setZeroedCollapsed(on) {
  try { localStorage.setItem('golens.zeroed', on ? '1' : ''); } catch (e) {}
  var t = document.getElementById('zeroed-toggle');
  if (t) t.setAttribute('aria-pressed', on ? 'true' : 'false');
  renderPinned();
}

// seriesNamesFor returns a panel's full series list: metric first, then any
// extra metrics (mirrors the server's panelMetrics dedupe).
function seriesNamesFor(p) {
  if (!p) return [];
  var out = [p.metric];
  (p.metrics || []).forEach(function (m) { if (m && out.indexOf(m) < 0) out.push(m); });
  return out;
}

var LEGEND_COLORS = ['#34d399', '#38bdf8', '#f59e0b', '#f472b6'];

// multiSeriesLegend renders the panel's interactive legend: click toggles the
// series' visibility across the panel's charts (hidden state lives in the
// session); dblclick re-shows everything. Edit mode adds a per-item remove ×.
function multiSeriesLegend(name, seriesNames) {
  var hidden = hiddenSeries(name);
  var edit = editMode();
  return '<div class="series-legend">' + seriesNames.map(function (m, i) {
    var off = hidden[m] ? ' legend-off' : '';
    var rm = edit && i > 0
      ? '<span class="legend-remove" title="remove series from panel" onclick="event.stopPropagation(); removePanelSeries(\'' + attrEsc(name) + '\', \'' + attrEsc(m) + '\')">&times;</span>'
      : '';
    return '<span class="legend-item' + off + '" data-series="' + attrEsc(m) + '" title="click: toggle series; double-click: show all" onclick="toggleSeries(this, \'' + attrEsc(name) + '\', \'' + attrEsc(m) + '\')" ondblclick="showAllSeries(\'' + attrEsc(name) + '\')">' +
      '<span class="legend-swatch" style="background:' + LEGEND_COLORS[i % LEGEND_COLORS.length] + '"></span>' + attrEsc(m) + rm + '</span>';
  }).join('') + '</div>';
}

// toggleSeries flips one series' visibility for a panel and redraws its
// charts with the remaining series.
function toggleSeries(el, panelName, metricName) {
  var all = {};
  try { all = JSON.parse(sessionStorage.getItem('golens.hidden-series') || '{}'); } catch (e) {}
  var hidden = all[panelName] || {};
  hidden[metricName] = !hidden[metricName];
  all[panelName] = hidden;
  try { sessionStorage.setItem('golens.hidden-series', JSON.stringify(all)); } catch (e) {}
  el.classList.toggle('legend-off', !!hidden[metricName]);
  redrawPanelCharts(panelName);
}

// showAllSeries clears a panel's hidden set and redraws.
function showAllSeries(panelName) {
  var all = {};
  try { all = JSON.parse(sessionStorage.getItem('golens.hidden-series') || '{}'); } catch (e) {}
  delete all[panelName];
  try { sessionStorage.setItem('golens.hidden-series', JSON.stringify(all)); } catch (e) {}
  var slot = document.querySelector('.pin-slot[data-pin-id="' + cssEsc(panelName) + '"]');
  if (slot) slot.querySelectorAll('.legend-item.legend-off').forEach(function (el) { el.classList.remove('legend-off'); });
  redrawPanelCharts(panelName);
}

// redrawPanelCharts re-runs the panel's chart draw with its current series
// visibility applied.
function redrawPanelCharts(panelName) {
  var slot = document.querySelector('.pin-slot[data-pin-id="' + cssEsc(panelName) + '"]');
  if (!slot) return;
  slot.querySelectorAll('canvas[data-history]').forEach(function (c) {
    var n = c.getAttribute('data-history');
    var panel = dashCfg.panels.find(function (p) { return p.metric === panelName; });
    var names = seriesNamesFor(panel);
    if (names.length > 1) {
      fetchJSON('/metrics/history?names=' + encodeURIComponent(names.join(',')) + '&' + historyQS(effectiveDuration(c)))
        .then(function (batch) { drawPanelSeries(c, panelName, names, batch); })
        .catch(function () {});
      return;
    }
    fetchJSON('/metrics/history?name=' + encodeURIComponent(n) + '&' + historyQS(effectiveDuration(c)))
      .then(function (s) {
        var hidden = hiddenSeries(panelName);
        var series = [{ name: n, points: (s && s.points) || [] }].filter(function (x) { return !hidden[x.name]; });
        drawChart(c, series, chartOptsFor(panelName, c));
      })
      .catch(function () {});
  });
}

// hiddenSeries reads a panel's hidden-series set.
function hiddenSeries(panelName) {
  var all = {};
  try { all = JSON.parse(sessionStorage.getItem('golens.hidden-series') || '{}'); } catch (e) {}
  return all[panelName] || {};
}

// chartOptsFor builds a drawChart opts bag from the panel config: the y-axis
// unit formatter, the log-scale flag, and the warn/crit reference lines.
function chartOptsFor(panelName, canvas) {
  var p = dashCfg.panels.find(function (x) { return x.metric === panelName; }) || {};
  return {
    fmtY: unitFormatter(p.unit),
    logScale: p.scale === 'log',
    thresholds: [p.warn_threshold, p.crit_threshold],
    annotations: canvas ? canvas._annotations || [] : []
  };
}

// unitFormatter maps a panel unit onto a y-axis label formatter (the default
// falls through to the chart's count formatting).
function unitFormatter(unit) {
  switch (unit) {
    case 'bytes': return fmtBytes;
    case 'ms': return function (v) { return fmtCount(v) + 'ms'; };
    case 's': return function (v) { return fmtCount(v) + 's'; };
    case 'percent': return function (v) { return fmtCount(v) + '%'; };
    case 'currency': return function (v) { return '$' + fmtCount(v); };
    case 'reqs': return function (v) { return fmtCount(v) + ' req'; };
  }
  return null;
}

// panelExportRow renders the panel's export menu: CSV/JSON download of the
// series' history and a PNG snapshot of the chart canvas. The panel name is
// resolved at click time from the nearest slot, so clones need no re-render.
function panelExportRow() {
  var items = ['csv', 'json', 'png'].map(function (f) {
    return '<button type="button" class="export-item" onclick="exportPanelFrom(this, \'' + f + '\')">' + f + '</button>';
  }).join('');
  return '<div class="panel-export">' +
    '<button type="button" class="export-btn" title="export panel data" onclick="this.nextElementSibling.hidden = !this.nextElementSibling.hidden">export ▾</button>' +
    '<span class="export-menu" hidden>' + items + '</span>' +
    '</div>';
}

// exportPanelFrom resolves the clicked panel's metric from its slot and
// downloads the requested format.
function exportPanelFrom(btn, format) {
  var slot = btn.closest('.pin-slot');
  exportPanel(slot ? slot.getAttribute('data-pin') : '', format);
}

// exportPanel downloads one panel's data (CSV/JSON) or snapshot (PNG).
function exportPanel(name, format) {
  var panel = dashCfg.panels.find(function (p) { return p.metric === name; });
  var slot = document.querySelector('.pin-slot[data-pin="' + cssEsc(name) + '"]');
  var names = seriesNamesFor(panel);
  if (!names.length) return;
  if (format === 'png') {
    var c = slot && slot.querySelector('canvas');
    if (!c) return;
    var a = document.createElement('a');
    a.href = c.toDataURL('image/png');
    a.download = name + '.png';
    a.click();
    return;
  }
  var url = '/metrics/export?names=' + encodeURIComponent(names.join(',')) +
    '&' + historyQS(effectiveDuration(slot));
  fetchJSON(url).then(function (series) {
    var text, mime;
    if (format === 'csv') {
      mime = 'text/csv';
      text = 'metric,timestamp,value\r\n';
      series.forEach(function (s) {
        (s.points || []).forEach(function (p) { text += '"' + s.name + '",' + p.t + ',' + p.v + '\r\n'; });
      });
    } else {
      mime = 'application/json';
      text = JSON.stringify(series, null, 2);
    }
    var blob = new Blob([text], { type: mime });
    var a = document.createElement('a');
    a.href = URL.createObjectURL(blob);
    a.download = name + '.' + format;
    a.click();
    URL.revokeObjectURL(a.href);
  }).catch(function (e) { showToast(e.message || 'export failed'); });
}

// unpinMetric removes every placement and the panel definition of one metric
// (the auto-expire path).
function unpinMetric(name) {
  var panel = dashCfg.panels.find(function (p) { return p.metric === name; });
  if (!panel) return;
  dashCfg.panels = dashCfg.panels.filter(function (p) { return p.metric !== name; });
  unplacePanel(panel.id);
  if (window.Alpine && Alpine.store('ui')) {
    var store = Alpine.store('ui');
    store.charts = store.charts.filter(function (x) { return x !== name; });
  }
  persistDash();
  renderPinned();
}

// --- edit mode -----------------------------------------------------------------

function editMode() { return document.body.classList.contains('edit-mode'); }

// setEditMode flips the layout-editing gate. The flag persists in
// localStorage, so a reload while editing stays in edit mode (view mode is
// the default when the flag is absent). The body.edit-mode class drives the
// CSS visibility of every .edit-only affordance.
function setEditMode(on) {
  document.body.classList.toggle('edit-mode', !!on);
  try { localStorage.setItem('golens.editmode', on ? '1' : ''); } catch (e) {}
  var b = document.getElementById('edit-toggle');
  if (b) b.setAttribute('aria-pressed', on ? 'true' : 'false');
  renderPinned();
}

function toggleEditMode() { setEditMode(!editMode()); }

// --- collapse ------------------------------------------------------------------

function collapsedMap() {
  try { return JSON.parse(localStorage.getItem('golens.collapsed') || '{}') || {}; } catch (e) { return {}; }
}
var secCollapsed = collapsedMap();

function toggleCollapse(sec) {
  if (!sec) return;
  var id = sec.getAttribute('data-section');
  if (secCollapsed[id]) delete secCollapsed[id]; else secCollapsed[id] = true;
  try { localStorage.setItem('golens.collapsed', JSON.stringify(secCollapsed)); } catch (e) {}
  refreshSections();
}

// refreshSections applies the three client-owned visibility/affordance rules:
// an empty band stays hidden in view mode (it is an edit-mode drop target),
// a collapsed band hides its body behind the header, and bands carry the
// draggable attribute in edit mode only (the re-parent drag handle; in view
// mode the attribute stays off so normal text selection works).
function refreshSections() {
  document.querySelectorAll('[data-section]').forEach(function (sec) {
    var body = sec.querySelector('.sec-body');
    if (!body) return;
    var empty = !body.querySelector('[data-block], .pin-slot');
    sec.hidden = !editMode() && empty;
    body.hidden = !!secCollapsed[sec.getAttribute('data-section')];
    var head = sec.querySelector('.sec-head');
    if (head) head.classList.toggle('sec-collapsed', body.hidden);
    sec.setAttribute('draggable', editMode() ? 'true' : 'false');
  });
}

// --- section persistence ---------------------------------------------------------

// normSections renders a section list in one comparable shape: server
// documents omit empty name/items/parent, DOM-built bands always carry them.
function normSections(list) {
  return JSON.stringify((list || []).map(function (s) {
    return { id: s.id, name: s.name || '', items: s.items || [], parent: s.parent || '', timeframe: s.timeframe || '' };
  }));
}

// persistSectionsFromDOM serializes the section bands back into
// dashCfg.sections (the DOM is authoritative for the items and the nesting it
// shows) and persists. No-op when nothing moved. The walk is depth-first in
// document order: parent = nearest band ancestor, child bands in DOM order.
// Items the server could not render — an unavailable block has no DOM node,
// and a wholly unavailable band has no DOM section — are carried forward from
// dashCfg.sections, so an edit-mode persist can never delete them from the
// saved layout; a carried block re-renders (at the end of its band) once its
// content becomes available, and a wholly dropped band is re-appended with
// its saved subtree intact.
function persistSectionsFromDOM() {
  var prevById = {};
  (dashCfg.sections || []).forEach(function (s) { prevById[s.id] = s; });
  var domSecs = Array.from(document.querySelectorAll('[data-section]'));
  var domIds = {}, inDom = {};
  domSecs.forEach(function (sec) {
    domIds[sec.getAttribute('data-section')] = true;
    sectionItemsIn(sec).forEach(function (it) { inDom[it.id] = true; });
  });
  var secs = [];
  function emit(sec, parentID) {
    var inp = sec.querySelector('.sec-rename-input');
    var name = inp ? inp.value.trim() : (sec.getAttribute('data-name') || '');
    var items = sectionItemsIn(sec).map(function (it) {
      return it.size ? { id: it.id, size: it.size } : it.id;
    });
    var prev = prevById[sec.getAttribute('data-section')];
    if (prev && prev.items) {
      prev.items.forEach(function (it) {
        var id = typeof it === 'string' ? it : it.id;
        if (inDom[id]) return;
        // A dynamic chart unit (histogram metric, endpoint) that did not
        // render is gone from the server, not temporarily unavailable —
        // carrying it forward would resurrect dead charts forever. The
        // fixed blocks and runtime units keep the carry-forward: their
        // absence is an availability dip, not a removal.
        var kind = unitKindOf(id);
        if (kind === 'hist' || kind === 'ep') return;
        var size = typeof it === 'string' ? '' : (it.size || '');
        items.push(size ? { id: id, size: size } : id);
      });
    }
    var tfs = sec.querySelector('.sec-tf');
    var out = { id: sec.getAttribute('data-section'), name: name, items: items, timeframe: tfs ? tfs.value : '' };
    if (parentID) out.parent = parentID;
    secs.push(out);
    var body = sec.querySelector('.sec-body');
    if (!body) return;
    Array.from(body.children).forEach(function (child) {
      if (child.hasAttribute('data-section')) emit(child, out.id);
    });
  }
  Array.from(document.querySelectorAll('main > [data-section]')).forEach(function (sec) {
    emit(sec, null);
  });
  // Bands the server dropped entirely keep their saved subtree untouched.
  (dashCfg.sections || []).forEach(function (s) {
    if (!domIds[s.id]) secs.push({ id: s.id, name: s.name || '', items: (s.items || []).slice(), parent: s.parent || '', timeframe: s.timeframe || '' });
  });
  if (normSections(secs) === normSections(dashCfg.sections)) return;
  dashCfg.sections = secs;
  persistDash();
  refreshSections();
}

function renameSection(input) {
  var sec = input.closest('[data-section]');
  if (!sec) return;
  var name = input.value.trim();
  sec.setAttribute('data-name', name);
  var label = sec.querySelector('.sec-name');
  if (label) label.textContent = name;
  persistSectionsFromDOM();
}

// deleteSection removes a band (the × beside the collapse chevron, edit mode
// only). A band holding items asks first — deleting it deletes the items with
// it: the DOM is authoritative, so removing the node and re-persisting drops
// the band and its subtree from the saved layout. Preset bands come back via
// Reset layout / a fresh layout, same as any other layout edit.
function deleteSection(ev, btn) {
  ev.stopPropagation(); // the header is a collapse click target
  var sec = btn.closest('[data-section]');
  if (!sec) return;
  var id = sec.getAttribute('data-section');
  var name = sec.getAttribute('data-name') || id;
  var items = sectionItemsIn(sec);
  if (items.length && !window.confirm('Delete section "' + name + '" and its ' + items.length + ' item' + (items.length > 1 ? 's' : '') + '?')) return;
  // Drop the band and its nested child bands from the saved doc BEFORE the
  // DOM walk: persistSectionsFromDOM carries forward saved bands absent from
  // the DOM (server-availability protection) and would resurrect the deleted
  // subtree otherwise.
  const removed = new Set([id]);
  let grew = true;
  while (grew) {
    grew = false;
    (dashCfg.sections || []).forEach(function (s) {
      if (s.parent && removed.has(s.parent) && !removed.has(s.id)) { removed.add(s.id); grew = true; }
    });
  }
  dashCfg.sections = (dashCfg.sections || []).filter(function (s) { return !removed.has(s.id); });
  delete secCollapsed[id];
  try { localStorage.setItem('golens.collapsed', JSON.stringify(secCollapsed)); } catch (e) {}
  sec.remove();
  persistSectionsFromDOM();
  // The walk above early-returns when the DOM already matches dashCfg (our
  // filter just applied that change), so persist the deletion explicitly.
  persistDash();
}

// setMetricSize records one span for a metric everywhere its chart renders:
// the card_sizes map (All Metrics / Hooks cards) and every pinned panel's
// config (My Charts slots). One metric, one size — the two stores are kept
// in lockstep so the All Metrics card and its pinned clone can never
// disagree. Empty size = back to the metric's default span.
function setMetricSize(metric, size) {
  if (size) {
    if (!dashCfg.card_sizes) dashCfg.card_sizes = {};
    dashCfg.card_sizes[metric] = size;
  } else if (dashCfg.card_sizes) {
    delete dashCfg.card_sizes[metric];
  }
  dashCfg.panels.forEach(function (p) {
    if (p.metric === metric) p.size = size || undefined;
  });
}

// effectiveSize resolves a size change from the paired dropdowns: a blank
// ("default") axis keeps the chart's CURRENT axis value (default cell 4x4
// when the chart has no span), and both blank clears back to the chart
// default — one pick is always enough, never a silent no-op.
function effectiveSize(selW, selH, current) {
  if (!selW && !selH) return '';
  var i = current.indexOf('x');
  var cw = i >= 0 ? current.slice(0, i) : '4';
  var ch = i >= 0 ? current.slice(i + 1) : '4';
  return (selW || cw) + 'x' + (selH || ch);
}

function setPanelSize(sel) {
  var slot = sel.closest('.pin-slot');
  if (!slot) return;
  var cols = slot.querySelector('.pin-cols');
  var rows = slot.querySelector('.pin-rows');
  var size = effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(slot));
  var metric = slot.getAttribute('data-pin');
  setMetricSize(metric, size);
  // Copies share the metric's size: restyle every placement of this metric
  // now instead of waiting for the next render pass.
  document.querySelectorAll('.pin-slot').forEach(function (s) {
    if (s.getAttribute('data-pin') === metric) s.className = 'pin-slot card card-grab ' + pinSizeClass(metric);
  });
  persistDash();
}

// setBlockSize applies the chosen W×H span to a section block or chart unit:
// the span class lands on the node immediately (the visual feedback the old
// persist-only path lacked), and persistSectionsFromDOM reads data-size back
// into the item's size field.
function setBlockSize(sel) {
  var block = sel.closest('.sec-block');
  if (!block) return;
  var cols = block.querySelector('.block-cols');
  var rows = block.querySelector('.block-rows');
  var size = effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(block));
  block.setAttribute('data-size', size || '');
  applySpanClass(block, size);
  persistSectionsFromDOM();
}

// applySpanClass swaps an element's card-<WxH> span class in place, so a
// resize is visible without waiting for the next server render.
function applySpanClass(el, size) {
  Array.from(el.classList).forEach(function (c) {
    if (/^card-\d+x\d+$/.test(c)) el.classList.remove(c);
  });
  if (size) el.classList.add('card-' + size);
}

// spanClassOf reads the card-<WxH> span an element currently renders with.
function spanClassOf(el) {
  var out = '';
  el.classList.forEach(function (c) {
    if (/^card-\d+x\d+$/.test(c)) out = c.slice(5);
  });
  return out;
}

// populateCardSizes fills every metric card's paired width×height dropdowns
// with the grid axis values, selecting the card's current span (defaulting
// each axis to 4 — the default cell — so the pair always shows numbers,
// never placeholder letters). The cards template renders the selects with
// only the leading "default" entry (it is shared with the HTMX fragments,
// which don't carry the page data), so this runs on boot and after every
// swap. Blocks and chart units get their options server-side; only their
// preselection is synced here.
function populateCardSizes() {
  var cols = GoLensConfig.panelCols || [];
  var rows = GoLensConfig.panelRows || [];
  document.querySelectorAll('[data-metric]').forEach(function (card) {
    var size = spanClassOf(card);
    var i = size.indexOf('x');
    var w = i >= 0 ? size.slice(0, i) : '4';
    var h = i >= 0 ? size.slice(i + 1) : '4';
    var cs = card.querySelector('.card-cols');
    var rs = card.querySelector('.card-rows');
    // The server template renders each select with exactly one (default)
    // option, so "unpopulated" means < 2 options — a zero-options check
    // would never fire and the dropdowns would stay empty for the life of
    // the page.
    if (cs && rs && cs.options.length < 2) {
      cs.innerHTML = '<option value="">auto</option>' + cols.map(function (c) { return '<option value="' + c + '">' + c + '</option>'; }).join('');
      rs.innerHTML = '<option value="">auto</option>' + rows.map(function (r) { return '<option value="' + r + '">' + r + '</option>'; }).join('');
    }
    if (cs) cs.value = w;
    if (rs) rs.value = h;
  });
  // Blocks and chart units preselect the span they currently render with
  // (units carry a server-side default); an unsized block selects its
  // "default" entries.
  document.querySelectorAll('.sec-block').forEach(function (block) {
    var cs = block.querySelector('.block-cols');
    var rs = block.querySelector('.block-rows');
    if (!cs || !rs) return;
    var size = spanClassOf(block);
    var i = size.indexOf('x');
    cs.value = i >= 0 ? size.slice(0, i) : '';
    rs.value = i >= 0 ? size.slice(i + 1) : '';
  });
}

// setCardSize records a per-card grid span for the metric rendered on a
// card (synced into every pinned placement of the same metric) and applies
// the span to the card immediately. A blank ("default") axis keeps the
// card's current axis, so one pick is always enough.
function setCardSize(sel) {
  var card = sel.closest('[data-metric]');
  if (!card) return;
  var cols = card.querySelector('.card-cols');
  var rows = card.querySelector('.card-rows');
  var size = effectiveSize(cols && cols.value, rows && rows.value, spanClassOf(card));
  setMetricSize(card.getAttribute('data-metric'), size);
  applySpanClass(card, size);
  persistDash();
}

// unpinSlot removes the one placement the × sits on; only the last
// placement's removal deletes the panel itself (the chart dies with its
// last copy).
function unpinSlot(btn) {
  var slot = btn.closest('.pin-slot');
  if (!slot) return;
  var id = slot.getAttribute('data-pin-id');
  var sec = slot.closest('[data-section]');
  var s = null;
  (dashCfg.sections || []).forEach(function (x) {
    if (sec && x.id === sec.getAttribute('data-section')) s = x;
  });
  if (s && s.items) {
    var i = s.items.findIndex(function (x) { return (typeof x === 'string' ? x : x.id) === id; });
    if (i >= 0) s.items.splice(i, 1);
  }
  if (placementCount(id)) {
    persistDash();
    renderPinned();
    return;
  }
  var p = panelByID(id);
  if (p) Alpine.store('ui').remove(p.metric);
}

// --- section drag & drop (edit mode only) -----------------------------------------

// Cross-band and within-band moves of blocks and pinned panels, plus band
// re-parenting: one live-move delegated handler on main. Drags that begin on
// a nested draggable (metric cards, runtime cards) belong to their own grids
// and are ignored here.
var dragSectionItem = null;
var dragSection = null;
function initSectionsDnD() {
  var main = document.querySelector('main');
  if (!main) return;
  main.addEventListener('dragstart', function (e) {
    if (!editMode()) return;
    if (e.target.closest('[data-metric]')) return;
    var el = e.target.closest('.sec-body > [data-block], .sec-body > .pin-slot');
    if (el) {
      if (e.target.closest('[draggable="true"]') !== el) return;
      dragSectionItem = el;
      el.classList.add('dragging');
      e.dataTransfer.effectAllowed = 'move';
      return;
    }
    // Band re-parenting: grab the header. Inputs/buttons keep their own
    // interaction (rename, move buttons).
    if (e.target.closest('input, select, button')) return;
    var sec = e.target.closest('[data-section]');
    if (!sec || sec.getAttribute('draggable') !== 'true') return;
    dragSection = sec;
    sec.classList.add('dragging');
    e.dataTransfer.effectAllowed = 'move';
  });
  main.addEventListener('dragover', function (e) {
    if (!dragSectionItem && !dragSection) return;
    if (dragSection && dragSection.contains(e.target)) return; // no drop on the dragged band's own chrome
    var body = e.target.closest('.sec-body');
    if (!body) {
      // Outdent zone: main's gaps and top-level band chrome sit outside
      // every .sec-body, so a band dragged there returns to top level —
      // the inverse of nesting, and the only way out of a nest. Item drags
      // have no top-level form and stay put.
      if (!dragSection) return;
      e.preventDefault();
      main.appendChild(dragSection);
      return;
    }
    if (dragSection) {
      // Structural guard: a band cannot drop into itself or one of its own
      // descendants. No preventDefault = no drop indication.
      var host = body.closest('[data-section]');
      if (host && dragSection.contains(host)) return;
      e.preventDefault();
      // Bands render after a band's own items: a drop lands at the end.
      body.appendChild(dragSection);
      return;
    }
    // Structural guard, mirroring the band one: a panel copy cannot land in
    // a band that already shows the same panel — two identical cards in one
    // band carry no information, and persisting one would 400 every layout
    // PUT and retry forever. The guard is the target band's OWN slots
    // (:scope >), never its nested child bands' — a panel may repeat once
    // per band. No preventDefault = no drop indication, no move.
    if (dragSectionItem.classList.contains('pin-slot')) {
      var dup = body.querySelector(':scope > .pin-slot[data-pin-id="' + cssEsc(dragSectionItem.getAttribute('data-pin-id')) + '"]');
      if (dup && dup !== dragSectionItem) return;
    }
    e.preventDefault();
    var next = null;
    var kids = Array.from(body.children);
    for (var i = 0; i < kids.length; i++) {
      var k = kids[i];
      if (k === dragSectionItem) continue;
      var r = k.getBoundingClientRect();
      if (e.clientY < r.top + r.height / 2) { next = k; break; }
    }
    if (next) body.insertBefore(dragSectionItem, next); else body.appendChild(dragSectionItem);
  });
  main.addEventListener('drop', function (e) {
    if (dragSectionItem || dragSection) e.preventDefault();
  });
  main.addEventListener('dragend', function () {
    if (dragSection) {
      dragSection.classList.remove('dragging');
      dragSection = null;
    }
    if (dragSectionItem) {
      dragSectionItem.classList.remove('dragging');
      dragSectionItem = null;
    }
    persistSectionsFromDOM();
  });
}

function initSectionsUI() {
  var main = document.querySelector('main');
  if (!main) return;
  // Whole header is the collapse click target; interactive children opt out.
  main.addEventListener('click', function (e) {
    if (e.target.closest('.sec-tf')) return;
    if (e.target.closest('.sec-rename-input, .block-actions, .pin-actions')) return;
    var head = e.target.closest('.sec-head');
    if (head) toggleCollapse(head.closest('[data-section]'));
  });
  main.addEventListener('keydown', function (e) {
    if ((e.key !== 'Enter' && e.key !== ' ') || e.target !== e.target.closest('.sec-head')) return;
    e.preventDefault();
    toggleCollapse(e.target.closest('[data-section]'));
  });
  initSectionsDnD();
}

// pinSizeClass returns the grid span class configured for a pinned panel:
// the panel's width×height size ("8x4" → card-8x4). Legacy or unknown sizes
// (the server heals legacy names on read) render as the default cell.
function pinSizeClass(name) {
  for (var i = 0; i < dashCfg.panels.length; i++) {
    var p = dashCfg.panels[i];
    if (p.metric === name && validPanelSize(p.size)) return 'card-' + p.size;
  }
  return '';
}

// --- line-chart panels (chart_type "line") -------------------------------------

// Draw every canvas[data-history] on the page: one history fetch per
// (metric, timeframe) pair, rendered into each matching canvas (a pinned clone
// duplicates the #charts canvas, so both must draw). The window is each
// canvas's effective timeframe (band override, else global). htmx swaps
// recreate the canvases, so this re-runs after every swap via renderPinned.
var lineInflight = {};
function drawLineCharts() {
  var groups = {};
  document.querySelectorAll('canvas[data-history]').forEach(function (c) {
    var panelName = panelNameForCanvas(c);
    var names = seriesNamesFor(dashCfg.panels.find(function (p) { return p.metric === panelName; }));
    var qs = historyQS(effectiveDuration(c));
    // A multi-series panel draws every named metric on one chart: one batch
    // fetch covers the panel's series list (its own group).
    var k = names.length > 1
      ? 'multi:' + panelName + '|' + names.join(',') + '|' + qs
      : c.getAttribute('data-history') + '|' + qs;
    (groups[k] = groups[k] || { multi: names.length > 1, panel: panelName, names: names, name: c.getAttribute('data-history'), qs: qs, canvases: [] }).canvases.push(c);
  });
  Object.keys(groups).forEach(function (k) {
    if (lineInflight[k]) return;
    lineInflight[k] = true;
    var g = groups[k];
    var url = g.multi
      ? '/metrics/history?names=' + encodeURIComponent(g.names.join(',')) + '&' + g.qs
      : '/metrics/history?name=' + encodeURIComponent(g.name) + '&' + g.qs;
    fetchJSON(url)
      .then(function (res) {
        g.canvases.forEach(function (c) {
          c._annotations = annotationsFor(g.name);
          c._agg = panelAgg;
          c._statsPanel = g.panel;
          if (g.multi) { drawPanelSeries(c, g.panel, g.names, res); return; }
          var points = (res && res.points) || [];
          var hidden = hiddenSeries(g.panel);
          var series = hidden[g.name] ? [] : [{ name: g.name, points: points }];
          drawChart(c, series, chartOptsFor(g.panel, c));
        });
      })
      .catch(function () {})
      .then(function () { delete lineInflight[k]; });
  });
}

// drawPanelSeries renders one multi-series panel canvas from a batch history
// payload, honoring the legend's hidden set.
function drawPanelSeries(c, panelName, names, batch) {
  var hidden = hiddenSeries(panelName);
  var series = names.filter(function (n) { return !hidden[n]; }).map(function (n) {
    return { name: n, points: (batch[n] && batch[n].points) || [] };
  });
  drawChart(c, series, chartOptsFor(panelName, c));
}

// panelNameForCanvas resolves the owning panel's metric name for a canvas:
// the nearest pin-slot's data-pin, or the canvas's own metric (the
// server-rendered grid card) when it floats free.
function panelNameForCanvas(c) {
  var slot = c.closest('.pin-slot');
  return (slot && slot.getAttribute('data-pin')) || c.getAttribute('data-history');
}

// annotationsFor returns the page bootstrap's event markers for one metric.
function annotationsFor(name) {
  var a = GoLensConfig.annotations || {};
  return a[name] || [];
}
drawLineCharts(); // initial pass for the server-rendered grid (scripts are deferred)

function applyFilter() {
  var q = (document.getElementById('search').value || '').toLowerCase();
  document.querySelectorAll('#charts [data-metric]').forEach(function (el) {
    el.style.display = (!q || el.dataset.metric.toLowerCase().indexOf(q) >= 0) ? '' : 'none';
  });
}

// sortCharts reorders the All Metrics cards to match the persisted order
// (unknown/new metrics appended at the end). Called after every HTMX swap so
// the server's order doesn't clobber the user's custom arrangement.
function sortCharts() {
  var grid = document.getElementById('charts');
  if (!grid) return;
  var order = dashCfg.order.all_metrics || [];
  var cards = Array.from(grid.querySelectorAll('[data-metric]'));
  if (cards.length <= 1) return;
  var idx = function (name) { var i = order.indexOf(name); return i < 0 ? Infinity : i; };
  cards.sort(function (a, b) { return idx(a.dataset.metric) - idx(b.dataset.metric); });
  // Cards live inside the section's grid wrapper div, not directly under
  // #charts — re-append to their real parent to keep the grid intact.
  var parent = cards[0].parentNode;
  cards.forEach(function (c) { parent.appendChild(c); });
}

// Drag-and-drop for the All Metrics grid. Uses event delegation on the
// persistent #charts container so listeners survive HTMX innerHTML swaps.
var dragCard = null;
function initMetricsDnD() {
  var grid = document.getElementById('charts');
  if (!grid) return;
  grid.addEventListener('dragstart', function (e) {
    if (!editMode()) return;
    var card = e.target.closest('[data-metric]');
    if (!card) return;
    dragCard = card;
    card.classList.add('dragging');
    e.dataTransfer.effectAllowed = 'move';
  });
  grid.addEventListener('dragend', function (e) {
    var card = e.target.closest('[data-metric]');
    if (card) { card.classList.remove('dragging'); }
    dragCard = null;
  });
  grid.addEventListener('dragover', function (e) {
    if (!dragCard) return;
    var target = e.target.closest('[data-metric]');
    if (!target || target === dragCard) return;
    e.preventDefault();
    var r = target.getBoundingClientRect();
    var after = (e.clientY - r.top) > r.height / 2;
    if (after) target.after(dragCard); else target.before(dragCard);
  });
  grid.addEventListener('drop', function (e) {
    if (!dragCard) return;
    e.preventDefault();
    saveOrder(metricNames());   // persist the new arrangement
  });
}

// After each HTMX swap: restore custom order, reapply search filter, refresh
// pins, and repopulate the swapped-in cards' size dropdowns.
document.body.addEventListener('htmx:afterSwap', function () { sortCharts(); applyFilter(); renderPinned(); applyHookOrder(); populateCardSizes(); populateSeriesOptions(); });

// --- card data polling ----------------------------------------------------------
// The card grids no longer swap HTML on every poll: pollCards fetches the
// server's card projection (?format=cards) and patches each card's value
// bearing nodes in place — display value, gauge needle + scale, histogram
// bars, HTTP columns. A full HTMX swap runs only when the card set itself
// changed (a metric appeared or vanished), so hover tooltips, canvas charts,
// and scroll position survive ordinary refreshes. The JSON poll re-runs
// drawLineCharts on its tick (the golens-poll listener below), so pinned
// charts advance without an HTMX swap; the set itself only changes through
// those swaps, which is when the collapse/missing states re-render.

function patchCard(el, c) {
  var v = el.querySelector('.metric-value');
  if (v && v.textContent !== c.display_value) v.textContent = c.display_value;
  // gauge dial: needle angle, value-row "/ max", scale end labels, aria
  var needle = el.querySelector('.gauge-needle');
  if (needle && needle.getAttribute('transform') !== 'rotate(' + c.needle_deg + ' 50 50)') {
    needle.setAttribute('transform', 'rotate(' + c.needle_deg + ' 50 50)');
  }
  if (needle) {
    var of = el.querySelector('.gauge-scale-of');
    var maxStr = String(c.max_value);
    if (of && of.textContent !== '/ ' + maxStr) of.textContent = '/ ' + maxStr;
    var scaleRow = el.querySelectorAll('.gauge-scale-row span');
    if (scaleRow.length === 2 && scaleRow[1].textContent !== maxStr) scaleRow[1].textContent = maxStr;
    var svg = needle.closest('svg[role="img"]');
    if (svg) {
      var label = svg.getAttribute('aria-label') || '';
      var parts = label.split(' on a scale from ');
      if (parts.length === 2) {
        var want = parts[0] + ' on a scale from ' + c.min_value + ' to ' + c.max_value;
        if (label !== want) svg.setAttribute('aria-label', want);
      }
    }
  }
  // histogram bars: height + tooltip per bucket, in template order
  var bars = el.querySelectorAll('.bar-chart .bar');
  if (c.bars && c.bars.length && bars.length === c.bars.length) {
    c.bars.forEach(function (b, i) {
      var bar = bars[i];
      var zero = b.height_pct === 0;
      var wantClass = 'bar ' + (zero ? 'bar-zero' : 'bar-histogram');
      if (bar.getAttribute('class') !== wantClass) bar.setAttribute('class', wantClass);
      if (!zero && bar.style.height !== b.height_pct + '%') bar.style.height = b.height_pct + '%';
      var tip = bar.querySelector('.bar-tip');
      if (tip && tip.textContent !== b.label) tip.textContent = b.label;
    });
    var stats = el.querySelectorAll('.bar-stats span > span');
    if (stats.length === 3) {
      var snap = c.snapshot || {};
      var want = [String(snap.count || 0), fmtFloatClient(snap.sum || 0) + 's', fmtFloatClient(snap.avg || 0) + 's'];
      ['count', 'sum', 'avg'].forEach(function (k, i) { if (stats[i].textContent !== want[i]) stats[i].textContent = want[i]; });
    }
  }
  // http status columns
  var cols = el.querySelectorAll('.http-chart .http-col');
  if (c.http_columns && c.http_columns.length && cols.length === c.http_columns.length) {
    c.http_columns.forEach(function (col, i) {
      var node = cols[i];
      var bar = node.querySelector('.http-col-bar');
      var val = node.querySelector('.http-col-value');
      if (bar && bar.style.height !== col.height_pct + '%') bar.style.height = col.height_pct + '%';
      if (val && val.textContent !== col.display_value) val.textContent = col.display_value;
    });
  }
}

// fmtFloatClient mirrors the server's fmt float template helper (whole numbers
// render bare, otherwise two decimals) for the patched bar stats.
function fmtFloatClient(v) {
  if (v === Math.trunc(v)) return String(v);
  return v.toFixed(2);
}

function pollCards() {
  if (document.hidden || document.body.dataset.paused) return;
  const apply = function (url, containerId) {
    return fetchJSON(url).then(function (cards) {
      if (!Array.isArray(cards)) return {};
      const container = document.getElementById(containerId);
      if (!container) return {};
      const domNames = Array.from(container.querySelectorAll('[data-metric]')).map(function (el) { return el.getAttribute('data-metric'); }).sort().join(',');
      const jsonNames = cards.map(function (c) { return c.snapshot && c.snapshot.name; }).sort().join(',');
      if (domNames !== jsonNames) {
        // card set changed: only a structural swap renders new/removed cards
        if (window.htmx) htmx.ajax('GET', url.split('?')[0], '#' + containerId);
        return {};
      }
      const byName = {};
      cards.forEach(function (c) { if (c.snapshot) byName[c.snapshot.name] = c; });
      return byName;
    }).catch(function () { return {}; });
  };
  Promise.all([apply('/metrics/data?format=cards', 'charts'), apply('/metrics/hooks?format=cards', 'hooks')]).then(function (results) {
    const byName = Object.assign({}, results[0], results[1]);
    const names = Object.keys(byName);
    if (!names.length) return;
    // patch every card carrying the metric anywhere on the page: the two
    // grids and pinned clones in layout sections (which the old HTML poll
    // never refreshed at all)
    let patched = 0;
    document.querySelectorAll('[data-metric]').forEach(function (el) {
      const c = byName[el.getAttribute('data-metric')];
      if (c) { patchCard(el, c); patched++; }
    });
    if (patched) document.body.dispatchEvent(new CustomEvent('golens-poll'));
  });
}
setInterval(pollCards, POLL_MS);
pollCards();

// The JSON card poll re-draws the line charts too (a fresh point per tick);
// renderPinned/HTMX swaps re-run it as well, the inflight guard dedupes.
document.body.addEventListener('golens-poll', function () { drawLineCharts(); });

// --- per-chart-unit components -------------------------------------------------
// The composite chart blocks (runtime health, histogram time-series, endpoint
// latency) dissolved into individual chart units the section layout places.
// One small Alpine component per unit kind: it fetches only the series its
// chart draws, on the page poll interval, re-resolving the band's effective
// timeframe each pass so selector changes land without a reload.

// unitTicker wires the shared poll lifecycle (page interval, hidden-tab and
// timeframe-change gates) onto a unit's refresh callback.
function unitTicker(el, refresh) {
  var tick = function () { if (!document.hidden) refresh(); };
  refresh();
  setInterval(tick, POLL_MS);
  window.addEventListener('golens-tf', tick);
}

// unitHistory fetches the named series batch with the element's effective
// timeframe (band override, else the dashboard-global window).
function unitHistory(names, el) {
  return fetchJSON('/metrics/history?names=' + encodeURIComponent(names.join(',')) + '&' + historyQS(effectiveDuration(el)));
}

// lastPoint returns a series' latest value, or the fallback when empty.
function lastPoint(points, fallback) {
  return points.length ? points[points.length - 1].v : fallback;
}

// Endpoint latency unit: p50 / p95 / p99 bars for the endpoint named on the
// root element (data-method / data-path). Polls the shared endpoints payload
// and picks its own entry; a zeroed stand-in covers the pre-traffic state.
function epUnit() {
  return {
    method: '', path: '', snap: null,
    init() {
      var root = this.$el;
      this.method = root.getAttribute('data-method');
      this.path = root.getAttribute('data-path');
      var self = this;
      unitTicker(root, function () { self.refresh(); });
    },
    get d() { return this.snap || { count: 0, avg: 0, p50: 0, p95: 0, p99: 0 }; },
    refresh() {
      var self = this;
      fetchJSON('/metrics/endpoints').then(function (list) {
        self.snap = (list || []).find(function (e) { return e.method === self.method && e.path === self.path; }) || null;
      }).catch(function () {});
    },
    // Bar height relative to this endpoint's p99 (the tallest bar).
    h(v) {
      var max = this.d.p99 || 0.001;
      return Math.max(2, Math.round((v / max) * 100));
    },
    fmt(v) { if (v >= 1) return v.toFixed(2); if (v >= 0.01) return v.toFixed(3); return v.toFixed(4); }
  };
}

// Hooks section: reorder support for hook metrics. The grid's drag-and-drop
// is the delegated listener in setupDnD; hook cards carry the same per-card
// size dropdowns as the All Metrics grid (both render the cards template).
function hooksSection() {
  return {
    init() { this.setupDnD(); },
    setupDnD() {
      var grid = document.getElementById('hooks');
      if (!grid) return;
      // Apply persisted order on load
      applyHookOrder();
      // Setup drag-and-drop
      var dragCard = null;
      grid.addEventListener('dragstart', function (e) {
        if (!editMode()) return;
        var card = e.target.closest('[data-metric]');
        if (!card) return;
        dragCard = card;
        card.classList.add('dragging');
        e.dataTransfer.effectAllowed = 'move';
      });
      grid.addEventListener('dragend', function (e) {
        var card = e.target.closest('[data-metric]');
        if (card) { card.classList.remove('dragging'); }
        dragCard = null;
      });
      grid.addEventListener('dragover', function (e) {
        if (!dragCard) return;
        var target = e.target.closest('[data-metric]');
        if (!target || target === dragCard) return;
        e.preventDefault();
        var r = target.getBoundingClientRect();
        var after = (e.clientY - r.top) > r.height / 2;
        if (after) target.after(dragCard); else target.before(dragCard);
      });
      grid.addEventListener('drop', function (e) {
        if (!dragCard) return;
        e.preventDefault();
        var names = Array.from(grid.querySelectorAll('[data-metric]')).map(function (el) { return el.dataset.metric; });
        saveHookOrder(names);
      });
    }
  };
}

// Hooks section ordering helpers, backed by the dashboard config document.
function saveHookOrder(names) { dashCfg.order.hooks = names; persistDash(); }

// Re-apply the persisted hook order to the (server-rendered) hooks grid.
// Called after HTMX swaps so the server's order doesn't clobber the user's.
function applyHookOrder() {
  var grid = document.getElementById('hooks');
  if (!grid) return;
  var saved = dashCfg.order.hooks || [];
  if (saved.length === 0) return;
  var cards = Array.from(grid.querySelectorAll('[data-metric]'));
  if (!cards.length) return;
  var idx = function (name) { var i = saved.indexOf(name); return i < 0 ? Infinity : i; };
  cards.sort(function (a, b) { return idx(a.dataset.metric) - idx(b.dataset.metric); });
  // Cards live inside the section's grid wrapper div, not directly under
  // #hooks — re-append to their real parent to keep the grid intact.
  var parent = cards[0].parentNode;
  cards.forEach(function (c) { parent.appendChild(c); });
}

// Cardinality stat units: one Alpine component per stat tile (series /
// dropped). The cap tile is pure config (cardinalityCap) and polls nothing.
function cardinalityStat(kind) {
  return {
    metrics: [],
    init() {
      var self = this;
      unitTicker(this.$el, function () { self.refresh(); });
    },
    refresh() {
      var self = this;
      fetchJSON('/metrics/cardinality').then(function (d) { self.metrics = d || []; }).catch(function () {});
    },
    get totalSeries() { return this.metrics.reduce(function (s, m) { return s + m.series; }, 0); },
    get totalDropped() { return this.metrics.reduce(function (s, m) { return s + m.dropped; }, 0); },
    get metricCount() { return this.metrics.length; }
  };
}

function cardinalityCap(maxSeries) {
  return {
    maxSeries: maxSeries || 0
  };
}

// Cardinality panel: polls /metrics/cardinality and shows per-metric series
// stats. Visibility/collapse is owned by the generic section header, so the
// component only feeds data.
function cardinalityPanel(maxSeries) {
  return {
    metrics: [],
    maxSeries: maxSeries,
    init() { this.load(); setInterval(() => { if (!document.hidden) this.load(); }, POLL_MS); },
    load() {
      fetchJSON('/metrics/cardinality').then(d => { this.metrics = d || []; }).catch(() => {});
    },
    get totalSeries() { return this.metrics.reduce((s, m) => s + m.series, 0); },
    get totalDropped() { return this.metrics.reduce((s, m) => s + m.dropped, 0); },
    get metricCount() { return this.metrics.length; },
    usagePct(m) {
      if (!m.max_series) return 0;
      return Math.round((m.series / m.max_series) * 100);
    }
  };
}

// Boot: restore edit mode, wire the section UI, apply persisted All Metrics
// order + wire up its drag-and-drop, then load the server-side dashboard
// layout document (falls back to the localStorage boot state when
// unavailable). A pause from before a reload is restored so it survives
// refreshes.
document.addEventListener('DOMContentLoaded', function () {
  var isEmbed = document.body.dataset.embed === '1';
  if (!isEmbed) {
    try { setEditMode(localStorage.getItem('golens.editmode') === '1'); } catch (e) { setEditMode(false); }
    initSectionsUI();
    loadDash();
  }
  sortCharts(); applyFilter(); initMetricsDnD(); renderPinned(); populateCardSizes(); populateSectionOptions(); populateSeriesOptions();
  // Restore the client-side view toggles: the aggregation selector and the
  // zeroed-panel collapse checkbox.
  var aggSel = document.getElementById('agg-select');
  if (aggSel) aggSel.value = panelAgg;
  var zeroed = document.getElementById('zeroed-toggle');
  if (zeroed) zeroed.checked = zeroedCollapsed();
  try {
    if (sessionStorage.getItem('golens.paused') === '1') {
      setPaused(true);
      var check = document.getElementById('pause-check');
      if (check) check.checked = true;
    }
  } catch (e) {}
});

// setPaused gates every poll (HTMX trigger filters + Alpine intervals check
// body.dataset.paused) and persists across reloads via sessionStorage.
function setPaused(p) {
  if (p) document.body.dataset.paused = '1';
  else delete document.body.dataset.paused;
  try { sessionStorage.setItem('golens.paused', p ? '1' : ''); } catch (e) {}
}

// resetLayout clears the dashboard layout everywhere: an empty server
// document, the localStorage fallback keys, and the in-memory state. The
// section bands return to the server-rendered effective layout; collapse
// state resets with the layout (edit mode is a UI mode, not layout, and
// survives).
function resetLayout() {
  dashCfg = { version: 1, panels: [], order: { all_metrics: [], hooks: [], endpoints: [] }, http_card_view: '', timeframe: '', sections: bootSections() };
  tfStartSec = 0;
  ['golens.charts', 'golens.order', 'golens.hooksorder', 'golens.eporder', 'golens.httpview', 'golens.timeframe', 'golens.tfstart', 'golens.collapsed'].forEach(function (k) {
    try { localStorage.removeItem(k); } catch (e) {}
  });
  secCollapsed = {};
  if (window.Alpine && Alpine.store('ui')) Alpine.store('ui').charts = [];
  applyDash();
  if (!dashRemote) { showToast('layout reset', 'success'); return; }
  // DELETE (not an empty PUT): the server drops the saved document, which is
  // the seed-once reset state — presets re-apply on the next page load.
  fetchJSON('/metrics/config', { method: 'DELETE' })
    .then(function () { showToast('layout reset', 'success'); })
    .catch(function () { showToast('layout reset locally'); });
}

// "/" focuses the search box from anywhere (unless the user is typing).
document.addEventListener('keydown', function (e) {
  if (e.key !== '/' || e.ctrlKey || e.metaKey || e.altKey) return;
  var t = e.target;
  if (t && (t.tagName === 'INPUT' || t.tagName === 'TEXTAREA' || t.tagName === 'SELECT' || t.isContentEditable)) return;
  var s = document.getElementById('search');
  if (s) { e.preventDefault(); s.focus(); }
});

// Pause all polling while the tab is hidden; resume on return. HTMX polling
// checks body.dataset.hidden; the Alpine components check document.hidden.
document.addEventListener('visibilitychange', function () {
  if (document.hidden) { document.body.dataset.hidden = '1'; } else { delete document.body.dataset.hidden; }
});

// --- alert status dot + pill ----------------------------------------------------
// Polls the alerter's firing count (when alerts are compiled in) and drives
// the header status dot and the Alerts-link count pill; the alerts page
// shares applyAlertStatus via its own poll.
function applyAlertStatus(n) {
  var dot = document.getElementById('brand-dot');
  if (dot) dot.classList.toggle('brand-dot-alert', n > 0);
  var pill = document.getElementById('alert-count');
  if (pill) {
    pill.textContent = n + ' firing';
    pill.hidden = n === 0;
  }
}

function pollAlertStatus() {
  if (!GoLensConfig.alertsEnabled || document.hidden) return;
  fetchJSON('/metrics/alerts/status').then(function (d) { applyAlertStatus((d && d.firing) || 0); }).catch(function () {});
}

setInterval(pollAlertStatus, POLL_MS);

// Cooldown ring: depletes over the poll interval, shows remaining seconds,
// resets on each HTMX refresh, and freezes while paused. Turns red when the
// previous refresh failed, green when successful.
(function () {
  var pollMs = POLL_MS;
  var ring = document.getElementById('cooldown-ring');
  var label = document.getElementById('cooldown-label');
  if (!ring || !label || !pollMs) return;
  var r = 14;
  var circ = 2 * Math.PI * r;
  ring.style.strokeDasharray = circ;
  ring.style.strokeDashoffset = 0;
  var start = performance.now();
  var pausedAt = 0;
  function frame(now) {
    if (document.body.dataset.paused) {
      if (!pausedAt) { pausedAt = now; label.textContent = 'II'; }
    } else {
      if (pausedAt) { start += now - pausedAt; pausedAt = 0; }
      var remaining = pollMs - (now - start);
      var frac = Math.max(0, Math.min(1, remaining / pollMs)); // 1 → 0
      ring.style.strokeDashoffset = circ * (1 - frac);
      label.textContent = Math.max(0, Math.ceil(remaining / 1000));
    }
    requestAnimationFrame(frame);
  }
  requestAnimationFrame(frame);
  document.body.addEventListener('htmx:afterRequest', function (evt) {
    start = performance.now();
    var ok = evt.detail.successful;
    ring.setAttribute('stroke', ok ? '#34d399' : '#ef4444');
    pollAlertStatus(); // refresh the status dot/pill on the same poll tick
  });
  // The JSON card poller doesn't travel through HTMX; reset the ring and the
  // status dot on its ticks too.
  document.body.addEventListener('golens-poll', function () {
    start = performance.now();
    ring.setAttribute('stroke', '#34d399');
    pollAlertStatus();
  });
})();

// --- shared canvas line chart -------------------------------------------------

function drawChart(canvasId, series, opts) {
  // Accepts a canvas element or an element id; line-chart panels pass
  // elements because a pinned clone duplicates the #charts card (and its id).
  var canvas = (typeof canvasId === 'string') ? document.getElementById(canvasId) : canvasId;
  if (!canvas) return;
  var ctx = canvas.getContext('2d');
  var dpr = window.devicePixelRatio || 1;
  var rect = canvas.getBoundingClientRect();
  canvas.width = rect.width * dpr;
  canvas.height = rect.height * dpr;
  ctx.scale(dpr, dpr);
  var W = rect.width, H = rect.height;
  var pad = { top: 8, right: opts.padRight || 8, bottom: 20, left: 50 };
  var cw = W - pad.left - pad.right;
  var ch = H - pad.top - pad.bottom;

  ctx.clearRect(0, 0, W, H);
  if (!series.length || !series[0].points.length) {
    ctx.fillStyle = '#64748b';
    ctx.font = '11px ui-monospace, monospace';
    ctx.textAlign = 'center';
    ctx.fillText('no data yet', W / 2, H / 2);
    canvas._chartState = null;
    canvas._chartRedraw = function () { drawChart(canvas, series, opts); };
    return;
  }

  // Brush zoom: a client-side window over the fetched series (the panel's
  // own drag; the timeframe selectors fetch fresh data).
  var zoom = canvas._zoom;
  if (zoom) {
    series = series.map(function (s) {
      var pts = s.points.filter(function (p) { return p.t >= zoom.t0 && p.t <= zoom.t1; });
      return pts.length ? { name: s.name, points: pts } : s;
    });
    // Every series outside the brushed window (a stale zoom after a poll):
    // drop the zoom instead of drawing an empty chart.
    if (!series.some(function (s) { return s.points.length; })) zoom = null;
  }
  if (!series.length || !series[0].points.length) {
    ctx.fillStyle = '#64748b';
    ctx.font = '11px ui-monospace, monospace';
    ctx.textAlign = 'center';
    ctx.fillText('no data in window', W / 2, H / 2);
    canvas._chartState = null;
    canvas._chartRedraw = function () { drawChart(canvas, series, opts); };
    return;
  }

  // compute global min/max across all series
  var gMin = Infinity, gMax = -Infinity;
  series.forEach(function (s) { s.points.forEach(function (p) {
    if (p.min !== undefined) gMin = Math.min(gMin, p.min);
    if (p.max !== undefined) gMax = Math.max(gMax, p.max);
    gMin = Math.min(gMin, p.v);
    gMax = Math.max(gMax, p.v);
  }); });
  if (opts.logScale) {
    if (gMin <= 0) gMin = Math.max(gMax / 1000, gMax > 0 ? gMax / 100 : 1);
    gMax = Math.max(gMax, gMin * 10);
  }
  // Threshold reference lines widen the scale so warn/crit stay inside it.
  (opts.thresholds || []).forEach(function (t) {
    if (t && t > 0) { gMin = Math.min(gMin, t); gMax = Math.max(gMax, t); }
  });
  if (gMin === gMax) { gMin *= 0.9; gMax *= 1.1; }
  if (gMin === 0 && gMax === 0) { gMax = 1; }
  var range = gMax - gMin;

  // time range
  var tMin = Infinity, tMax = -Infinity;
  series[0].points.forEach(function (p) { tMin = Math.min(tMin, p.t); tMax = Math.max(tMax, p.t); });
  var tRange = tMax - tMin || 1;

  function xPos(t) { return pad.left + ((t - tMin) / tRange) * cw; }
  function yPos(v) {
    if (opts.logScale) {
      var lgMin = Math.log10(Math.max(gMin, 1e-9));
      var lgMax = Math.log10(Math.max(gMax, lgMin + 1e-9));
      var lg = Math.log10(Math.max(v, 1e-9));
      return pad.top + ch - ((lg - lgMin) / (lgMax - lgMin || 1)) * ch;
    }
    return pad.top + ch - ((v - gMin) / range) * ch;
  }

  // grid lines
  ctx.strokeStyle = '#1e293b';
  ctx.lineWidth = 1;
  for (var i = 0; i <= 4; i++) {
    var y = pad.top + (ch * i / 4);
    ctx.beginPath(); ctx.moveTo(pad.left, y); ctx.lineTo(pad.left + cw, y); ctx.stroke();
  }

  // Y-axis labels
  ctx.fillStyle = '#64748b';
  ctx.font = '10px ui-monospace, monospace';
  ctx.textAlign = 'right';
  for (var j = 0; j <= 4; j++) {
    var frac = j / 4;
    var v = opts.logScale
      ? Math.pow(10, Math.log10(Math.max(gMin, 1e-9)) + frac * (Math.log10(Math.max(gMax, 1e-9)) - Math.log10(Math.max(gMin, 1e-9))))
      : gMax - (range * frac);
    var yy = pad.top + (ch * frac);
    ctx.fillText((opts.fmtY || fmtCount)(v), pad.left - 6, yy + 3);
  }

  // X-axis labels
  ctx.textAlign = 'center';
  var steps = Math.min(series[0].points.length, 6);
  for (var k = 0; k <= steps; k++) {
    var t = tMin + (tRange * k / steps);
    var x = xPos(t);
    var d = new Date(t * 1000);
    var label = d.getHours().toString().padStart(2, '0') + ':' + d.getMinutes().toString().padStart(2, '0');
    ctx.fillText(label, x, pad.top + ch + 14);
  }

  // Threshold reference lines: warn amber, crit red, with edge tags.
  var thrColors = ['#f59e0b', '#f43f5e'];
  (opts.thresholds || []).forEach(function (t, ti) {
    if (!t || t <= 0 || t < gMin || t > gMax) return;
    var y = yPos(t);
    ctx.strokeStyle = thrColors[ti] || thrColors[0];
    ctx.lineWidth = 1;
    ctx.setLineDash([4, 3]);
    ctx.beginPath(); ctx.moveTo(pad.left, y); ctx.lineTo(pad.left + cw, y); ctx.stroke();
    ctx.setLineDash([]);
    ctx.fillStyle = thrColors[ti] || thrColors[0];
    ctx.textAlign = 'left';
    ctx.fillText((ti === 0 ? 'warn' : 'crit'), pad.left + 2, y - 2);
    ctx.textAlign = 'center';
  });

  // Annotations: vertical event ticks (alert firings) inside the window.
  (opts.annotations || []).forEach(function (a) {
    if (a.t < tMin || a.t > tMax) return;
    var x = xPos(a.t);
    ctx.strokeStyle = '#a78bfa';
    ctx.lineWidth = 1;
    ctx.beginPath(); ctx.moveTo(x, pad.top); ctx.lineTo(x, pad.top + ch); ctx.stroke();
    ctx.fillStyle = '#a78bfa';
    ctx.beginPath(); ctx.arc(x, pad.top + 4, 2.5, 0, Math.PI * 2); ctx.fill();
  });

  // draw each series
  var colors = ['#34d399', '#38bdf8', '#f59e0b', '#f472b6'];
  series.forEach(function (s, si) {
    var color = colors[si % colors.length];
    var pts = s.points;
    if (!pts.length) return;

    // min/max band
    if (pts[0].min !== undefined) {
      ctx.fillStyle = color + '15';
      ctx.beginPath();
      ctx.moveTo(xPos(pts[0].t), yPos(pts[0].max));
      pts.forEach(function (p) { ctx.lineTo(xPos(p.t), yPos(p.max)); });
      for (var m = pts.length - 1; m >= 0; m--) ctx.lineTo(xPos(pts[m].t), yPos(pts[m].min));
      ctx.closePath();
      ctx.fill();
    }

    // line
    ctx.strokeStyle = color;
    ctx.lineWidth = 1.5;
    ctx.beginPath();
    pts.forEach(function (p, i) {
      var x = xPos(p.t), y = yPos(p.v);
      if (i === 0) ctx.moveTo(x, y); else ctx.lineTo(x, y);
    });
    ctx.stroke();

    // end dot
    var last = pts[pts.length - 1];
    ctx.fillStyle = color;
    ctx.beginPath();
    ctx.arc(xPos(last.t), yPos(last.v), 3, 0, Math.PI * 2);
    ctx.fill();
  });

  // Render state for the hover tooltip (see drawChartHover): re-attached on
  // every redraw, so htmx swaps that recreate the canvas stay covered.
  canvas._chartState = { series: series, xPos: xPos, yPos: yPos, pad: pad, W: W, H: H, fmt: opts.fmtY || null, tMin: tMin, tMax: tMax, zoomed: !!zoom };
  canvas._annotations = opts.annotations || [];
  if (!canvas._chartRedraw || canvas._chartRedraw._base) {
    var baseRedraw = function () { drawChart(canvas, series, opts); };
    baseRedraw._base = true;
    canvas._chartRedraw = baseRedraw;
  }
  // Synced crosshairs: every canvas in the same section band redraws its
  // hover at the shared hover timestamp (only canvases already carrying
  // chart state — no fetch). _syncGuard breaks the ping-pong between
  // siblings: the originator's redraw re-triggers nobody.
  if (canvas._syncGuard) {
    canvas._syncGuard = false;
    var band = canvas.closest('[data-section]');
    if (band) {
      band.querySelectorAll('canvas').forEach(function (o) {
        if (o !== canvas && o._hoverT !== undefined && o._chartState) drawChartHover(o, o._hoverX, o._hoverY);
      });
    }
    canvas._syncGuard = true;
  }
  drawPanelStats(canvas, series);
}

// drawPanelStats renders the interactive legend's per-series summary stats
// (min / max / avg / last) into the panel's legend block, when present.
// Stats match by series name (the legend item's data-series), never by
// position — hidden series drop out of the drawn list, which would shift
// every index.
function drawPanelStats(canvas, series) {
  var slot = canvas.closest('.pin-slot');
  if (!slot) return;
  var legend = slot.querySelector('.series-legend');
  if (!legend) return;
  var agg = canvas._agg || 'avg';
  var byName = {};
  series.forEach(function (s) { if (s.name !== undefined) byName[s.name] = s; });
  legend.querySelectorAll('.legend-item').forEach(function (item) {
    var name = item.getAttribute('data-series');
    var stats;
    var s = byName[name];
    if (hiddenSeries(canvas._statsPanel || slot.getAttribute('data-pin'))[name]) {
      stats = 'hidden';
    } else if (!s || !s.points.length) {
      stats = 'no data';
    } else {
      var vals = s.points.map(function (p) { return p.v; });
      var min = Math.min.apply(null, vals), max = Math.max.apply(null, vals);
      var sum = vals.reduce(function (a, b) { return a + b; }, 0);
      var avg = sum / vals.length;
      var aggVal = agg === 'sum' ? sum : agg === 'min' ? min : agg === 'max' ? max : avg;
      stats = 'min ' + fmtCount(min) + ' / max ' + fmtCount(max) +
        ' / ' + agg + ' ' + fmtCount(aggVal) + ' / last ' + fmtCount(s.points[s.points.length - 1].v);
    }
    var statsEl = item.querySelector('.legend-stats');
    if (!statsEl) {
      statsEl = document.createElement('span');
      statsEl.className = 'legend-stats';
      item.appendChild(statsEl);
    }
    if (statsEl.textContent !== stats) statsEl.textContent = stats;
  });
}

// --- line chart hover ----------------------------------------------------------
// Hovering a chart shows what each line is (series name) and its value under
// the cursor, with a marker dot and a timestamp row. One delegated listener
// pair on document serves every chart canvas on the page, including ones htmx
// swaps in later — no per-canvas wiring to forget.

function clearChartHover(c) {
  if (c._chartRedraw) c._chartRedraw();
}

function drawChartHover(c, mx, my) {
  var st = c._chartState;
  if (!st) return;
  clearChartHover(c);
  var ctx = c.getContext('2d');
  var colors = ['#34d399', '#38bdf8', '#f59e0b', '#f472b6'];
  var rows = [], hoverT = null;
  // Crosshair: one vertical line at the hover position, drawn last so it
  // sits over the series but under the tooltip.
  var crossX = null;
  st.series.forEach(function (s, si) {
    var pts = s.points;
    if (!pts.length) return;
    // nearest sample to the cursor's x
    var best = pts[0], bd = Infinity;
    pts.forEach(function (p) {
      var d = Math.abs(st.xPos(p.t) - mx);
      if (d < bd) { bd = d; best = p; }
    });
    var x = st.xPos(best.t), y = st.yPos(best.v);
    if (crossX === null || Math.abs(x - mx) < Math.abs(crossX - mx)) crossX = x;
    var color = colors[si % colors.length];
    ctx.fillStyle = color;
    ctx.beginPath(); ctx.arc(x, y, 3.5, 0, Math.PI * 2); ctx.fill();
    ctx.strokeStyle = '#0f172a'; ctx.lineWidth = 1; ctx.stroke();
    rows.push({ color: color, name: s.name || ('series ' + (si + 1)), value: (st.fmt || fmtCount)(best.v) });
    if (hoverT === null) hoverT = best.t;
  });
  if (!rows.length) return;
  if (crossX !== null) {
    ctx.strokeStyle = 'rgba(148, 163, 184, 0.5)';
    ctx.lineWidth = 1;
    ctx.beginPath(); ctx.moveTo(crossX, st.pad.top); ctx.lineTo(crossX, st.H - st.pad.bottom); ctx.stroke();
  }
  var d = new Date(hoverT * 1000);
  rows.unshift({
    name: d.getHours().toString().padStart(2, '0') + ':' + d.getMinutes().toString().padStart(2, '0') + ':' + d.getSeconds().toString().padStart(2, '0'),
    value: '', time: true
  });

  // tooltip box: swatch + name left, value right-aligned
  ctx.font = '11px ui-monospace, monospace';
  var pad = 6, sw = 8, gap = 6, lineH = 15;
  var wMax = 0;
  rows.forEach(function (r) {
    r.nw = ctx.measureText(r.name).width;
    r.vw = r.value ? ctx.measureText(r.value).width : 0;
    wMax = Math.max(wMax, r.nw + (r.vw ? gap + r.vw : 0));
  });
  var bw = Math.ceil(wMax) + pad * 2 + (rows.some(r => !r.time) ? sw + gap : 0);
  var bh = rows.length * lineH + pad * 2;
  var bx = mx + 14;
  if (bx + bw > st.W) bx = Math.max(0, mx - bw - 14);
  var by = my - bh - 10;
  if (by < 0) by = Math.min(my + 14, st.H - bh);
  ctx.fillStyle = 'rgba(15, 23, 42, 0.95)';
  ctx.strokeStyle = '#334155';
  ctx.lineWidth = 1;
  ctx.beginPath();
  if (ctx.roundRect) ctx.roundRect(bx, by, bw, bh, 4); else ctx.rect(bx, by, bw, bh);
  ctx.fill(); ctx.stroke();

  ctx.textAlign = 'left';
  rows.forEach(function (r, i) {
    var ty = by + pad + i * lineH + 9;
    var tx = bx + pad;
    if (!r.time) {
      ctx.fillStyle = r.color;
      ctx.fillRect(tx, ty - 7, sw, sw);
      tx += sw + gap;
    }
    ctx.fillStyle = r.time ? '#64748b' : '#94a3b8';
    ctx.fillText(r.name, tx, ty);
    if (r.value) {
      ctx.fillStyle = '#e2e8f0';
      ctx.textAlign = 'right';
      ctx.fillText(r.value, bx + bw - pad, ty);
      ctx.textAlign = 'left';
    }
  });
}

document.addEventListener('mousemove', function (e) {
  var c = e.target;
  if (!(c instanceof HTMLCanvasElement)) return;
  var rect = c.getBoundingClientRect();
  var mx = e.clientX - rect.left, my = e.clientY - rect.top;
  if (c._brushing) return;
  if (!c._chartState) return;
  if (mx < 0 || my < 0 || mx > rect.width || my > rect.height) return;
  // Remember the hover for the synced-crosshair redraws (drawChart re-enters
  // drawChartHover on every sibling).
  c._hoverX = mx; c._hoverY = my;
  var st = c._chartState;
  // Recompute the hovered timestamp the same way drawChartHover does (nearest
  // sample of the first drawn series), then redraw the band's other charts at
  // the same timestamp — the synced crosshair.
  var s0 = st.series.find(function (s) { return s.points.length; });
  if (s0) {
    var best = s0.points[0], bd = Infinity;
    s0.points.forEach(function (p) {
      var d = Math.abs(st.xPos(p.t) - mx);
      if (d < bd) { bd = d; best = p; }
    });
    c._hoverT = best.t;
    c._syncGuard = true;
    syncCrosshairs(c);
  }
  drawChartHover(c, mx, my);
});
document.addEventListener('mouseout', function (e) {
  var c = e.target;
  if (c instanceof HTMLCanvasElement && c._chartState && (!e.relatedTarget || e.relatedTarget !== c)) {
    clearChartHover(c);
    c._hoverT = undefined;
    syncCrosshairs(c);
  }
});

// syncCrosshairs redraws the hover on every sibling canvas in the same band
// at its own last-hover position, so all crosshairs sit on the same timestamp.
function syncCrosshairs(src) {
  var band = src.closest('[data-section]');
  if (!band) return;
  band.querySelectorAll('canvas').forEach(function (o) {
    if (o === src || !o._chartState || o._hoverT === undefined) return;
    drawChartHover(o, o._hoverX, o._hoverY);
  });
}

// --- brush zoom ----------------------------------------------------------------
// Drag across a chart canvas to zoom into the dragged time window; double-
// click resets. State lives on the canvas (_zoom); the in-drag canvas is
// tracked at module level (a DOM event object cannot carry it between the
// separate mousedown/mousemove dispatches).

var brushCanvas = null;

function brushMove(e) {
  var c = brushCanvas;
  if (!c || !c._brushing) return;
  var rect = c.getBoundingClientRect();
  var mx = Math.max(0, Math.min(rect.width, e.clientX - rect.left));
  c._brushCur = mx;
  var ctx = c.getContext('2d');
  if (c._chartRedraw) c._chartRedraw();
  var st = c._chartState;
  if (!st) return;
  var x0 = Math.min(c._brushStart, mx), x1 = Math.max(c._brushStart, mx);
  ctx.fillStyle = 'rgba(56, 189, 248, 0.18)';
  ctx.fillRect(x0, st.pad.top, x1 - x0, st.H - st.pad.top - st.pad.bottom);
  ctx.strokeStyle = '#38bdf8';
  ctx.strokeRect(x0 + 0.5, st.pad.top + 0.5, x1 - x0 - 1, st.H - st.pad.top - st.pad.bottom - 1);
}

document.addEventListener('mousedown', function (e) {
  var c = e.target;
  if (!(c instanceof HTMLCanvasElement) || !c._chartState) return;
  if (editMode()) return; // edit-mode drags move cards, they never brush
  var rect = c.getBoundingClientRect();
  var mx = e.clientX - rect.left;
  if (mx < 0 || mx > rect.width) return;
  c._brushing = true;
  c._brushStart = mx;
  c._brushCur = mx;
  brushCanvas = c;
  e.preventDefault();
});
document.addEventListener('mousemove', function (e) {
  if (brushCanvas) brushMove(e);
});
document.addEventListener('mouseup', function (e) {
  var c = brushCanvas;
  if (!c || !c._brushing) return;
  brushCanvas = null;
  c._brushing = false;
  var rect = c.getBoundingClientRect();
  var mx = Math.max(0, Math.min(rect.width, e.clientX - rect.left));
  var x0 = Math.min(c._brushStart, mx), x1 = Math.max(c._brushStart, mx);
  c._brushStart = null; c._brushCur = null;
  var st = c._chartState;
  if (!st || x1 - x0 < 5) { if (c._chartRedraw) c._chartRedraw(); return; } // a click, not a drag
  // Pixels back to timestamps through the drawn window's linear mapping.
  var cw = st.W - st.pad.left - st.pad.right;
  var f0 = (x0 - st.pad.left) / cw, f1 = (x1 - st.pad.left) / cw;
  var t0 = st.tMin + f0 * (st.tMax - st.tMin);
  var t1 = st.tMin + f1 * (st.tMax - st.tMin);
  c._zoom = { t0: Math.round(t0), t1: Math.round(t1) };
  if (c._chartRedraw) c._chartRedraw();
});
document.addEventListener('dblclick', function (e) {
  var c = e.target;
  if (!(c instanceof HTMLCanvasElement) || !c._zoom) return;
  c._zoom = null;
  if (c._chartRedraw) c._chartRedraw();
});

// --- runtime chart units --------------------------------------------------------

// Runtime unit ids and the metric series each chart draws.
var RT_MEM_KEYS = ['go_memstats_sys_bytes', 'go_memstats_heap_inuse_bytes', 'go_memstats_alloc_bytes', 'go_memstats_heap_objects'];

// Memory Overview unit: the three byte series on the left axis, heap objects
// overlaid on the right.
function rtMemoryChart() {
  return {
    currentSysBytes: 0, currentHeapInuse: 0, currentMem: 0, currentHeapObj: 0,
    series: {},
    init() {
      var self = this;
      unitTicker(document.getElementById('rt-mem'), function () { self.refresh(); });
    },
    refresh() {
      var self = this;
      var el = document.getElementById('rt-mem');
      if (!el) return;
      unitHistory(RT_MEM_KEYS, el).then(function (h) {
        RT_MEM_KEYS.forEach(function (k) { self.series[k] = (h && h[k] && h[k].points) || []; });
        self.currentSysBytes = lastPoint(self.series['go_memstats_sys_bytes'], self.currentSysBytes);
        self.currentHeapInuse = lastPoint(self.series['go_memstats_heap_inuse_bytes'], self.currentHeapInuse);
        self.currentMem = lastPoint(self.series['go_memstats_alloc_bytes'], self.currentMem);
        self.currentHeapObj = lastPoint(self.series['go_memstats_heap_objects'], self.currentHeapObj);
        self.draw();
      }).catch(function () {});
      // also fetch current snapshot for live values
      fetchJSON('/metrics/data?format=json').then(function (snaps) {
        (snaps || []).forEach(function (s) {
          if (s.name === 'go_memstats_sys_bytes') self.currentSysBytes = s.value;
          if (s.name === 'go_memstats_heap_inuse_bytes') self.currentHeapInuse = s.value;
          if (s.name === 'go_memstats_alloc_bytes') self.currentMem = s.value;
          if (s.name === 'go_memstats_heap_objects') self.currentHeapObj = s.value;
        });
      }).catch(function () {});
    },
    draw() {
      var memByteSeries = [
        { name: 'go_memstats_sys_bytes', points: this.series['go_memstats_sys_bytes'] || [] },
        { name: 'go_memstats_heap_inuse_bytes', points: this.series['go_memstats_heap_inuse_bytes'] || [] },
        { name: 'go_memstats_alloc_bytes', points: this.series['go_memstats_alloc_bytes'] || [] }
      ];
      drawChart('rt-mem', memByteSeries, { fmtY: fmtBytes, padRight: 50 });
      // overlay heap objects on same canvas with right axis
      var heapObjPts = this.series['go_memstats_heap_objects'] || [];
      if (!heapObjPts.length) return;
      var canvas = document.getElementById('rt-mem');
      if (!canvas) return;
      var ctx = canvas.getContext('2d');
      var rect = canvas.getBoundingClientRect();
      var W = rect.width, H = rect.height;
      var pad = { top: 8, right: 50, bottom: 20, left: 50 };
      var cw = W - pad.left - pad.right;
      var ch = H - pad.top - pad.bottom;
      var tMin = Infinity, tMax = -Infinity;
      memByteSeries.forEach(s => s.points.forEach(p => { tMin = Math.min(tMin, p.t); tMax = Math.max(tMax, p.t); }));
      heapObjPts.forEach(p => { tMin = Math.min(tMin, p.t); tMax = Math.max(tMax, p.t); });
      var tRange = tMax - tMin || 1;
      var gMin = Infinity, gMax = -Infinity;
      heapObjPts.forEach(p => { gMin = Math.min(gMin, p.v); gMax = Math.max(gMax, p.v); });
      if (gMin === gMax) { gMin *= 0.9; gMax *= 1.1; }
      var range = gMax - gMin;
      function xP(t) { return pad.left + ((t - tMin) / tRange) * cw; }
      function yP(v) { return pad.top + ch - ((v - gMin) / range) * ch; }
      ctx.strokeStyle = '#f59e0b';
      ctx.lineWidth = 1.5;
      ctx.setLineDash([4, 3]);
      ctx.beginPath();
      heapObjPts.forEach((p, i) => { i === 0 ? ctx.moveTo(xP(p.t), yP(p.v)) : ctx.lineTo(xP(p.t), yP(p.v)); });
      ctx.stroke();
      ctx.setLineDash([]);
      ctx.fillStyle = '#f59e0b';
      ctx.font = '10px ui-monospace, monospace';
      ctx.textAlign = 'left';
      for (var i = 0; i <= 4; i++) {
        var v = gMax - (range * i / 4);
        ctx.fillText(fmtCount(v), pad.left + cw + 4, pad.top + (ch * i / 4) + 3);
      }
      // Hover-clear must restore this card's dashed right-axis overlay too, not
      // just the base drawChart output.
      var comp = this;
      var memCanvas = document.getElementById('rt-mem');
      if (memCanvas) memCanvas._chartRedraw = function () { comp.draw(); };
    }
  };
}

// CPU Usage unit: cpu percent with goroutines overlaid on the right axis.
function rtCpuChart() {
  return {
    cpuPct: 0,
    series: {},
    init() {
      var self = this;
      unitTicker(document.getElementById('rt-cpu'), function () { self.refresh(); });
    },
    refresh() {
      var self = this;
      var el = document.getElementById('rt-cpu');
      if (!el) return;
      unitHistory(['cpu_usage_percent', 'go_goroutines'], el).then(function (h) {
        self.series.cpu = (h && h.cpu_usage_percent && h.cpu_usage_percent.points) || [];
        self.series.goro = (h && h.go_goroutines && h.go_goroutines.points) || [];
        self.cpuPct = lastPoint(self.series.cpu, self.cpuPct);
        self.draw();
      }).catch(function () {});
      fetchJSON('/metrics/data?format=json').then(function (snaps) {
        (snaps || []).forEach(function (s) {
          if (s.name === 'cpu_usage_percent') self.cpuPct = s.value;
        });
      }).catch(function () {});
    },
    draw() {
      var cpuPts = this.series.cpu || [];
      var goroPts = this.series.goro || [];
      drawChart('rt-cpu', [{ name: 'cpu_usage_percent', points: cpuPts }], { fmtY: v => v.toFixed(0) + '%', padRight: 40 });
      // overlay goroutines on same canvas
      if (!goroPts.length) return;
      var cpuCanvas = document.getElementById('rt-cpu');
      if (!cpuCanvas) return;
      var cctx = cpuCanvas.getContext('2d');
      var crect = cpuCanvas.getBoundingClientRect();
      var cW = crect.width, cH = crect.height;
      var cpad = { top: 8, right: 40, bottom: 20, left: 50 };
      var ccw = cW - cpad.left - cpad.right;
      var cch = cH - cpad.top - cpad.bottom;
      var ctMin = Infinity, ctMax = -Infinity;
      cpuPts.forEach(p => { ctMin = Math.min(ctMin, p.t); ctMax = Math.max(ctMax, p.t); });
      goroPts.forEach(p => { ctMin = Math.min(ctMin, p.t); ctMax = Math.max(ctMax, p.t); });
      var ctRange = ctMax - ctMin || 1;
      var cgMin = Infinity, cgMax = -Infinity;
      goroPts.forEach(p => { cgMin = Math.min(cgMin, p.v); cgMax = Math.max(cgMax, p.v); });
      if (cgMin === cgMax) { cgMin *= 0.9; cgMax *= 1.1; }
      var crange = cgMax - cgMin;
      function cxP(t) { return cpad.left + ((t - ctMin) / ctRange) * ccw; }
      function cyP(v) { return cpad.top + cch - ((v - cgMin) / crange) * cch; }
      cctx.strokeStyle = '#38bdf8';
      cctx.lineWidth = 1.5;
      cctx.setLineDash([4, 3]);
      cctx.beginPath();
      goroPts.forEach((p, i) => { i === 0 ? cctx.moveTo(cxP(p.t), cyP(p.v)) : cctx.lineTo(cxP(p.t), cyP(p.v)); });
      cctx.stroke();
      cctx.setLineDash([]);
      cctx.fillStyle = '#38bdf8';
      cctx.font = '10px ui-monospace, monospace';
      cctx.textAlign = 'left';
      for (var n = 0; n <= 4; n++) {
        var cv = cgMax - (crange * n / 4);
        cctx.fillText(Math.round(cv).toString(), cpad.left + ccw + 4, cpad.top + (cch * n / 4) + 3);
      }
      // Same overlay-restore rule as the memory card.
      var comp = this;
      cpuCanvas._chartRedraw = function () { comp.draw(); };
    }
  };
}

// App Goroutines unit: the goroutine count series alone.
function rtGoroChart() {
  return {
    currentGoro: 0,
    init() {
      var self = this;
      unitTicker(document.getElementById('rt-goro'), function () { self.refresh(); });
    },
    refresh() {
      var self = this;
      var el = document.getElementById('rt-goro');
      if (!el) return;
      unitHistory(['go_goroutines'], el).then(function (h) {
        var pts = (h && h.go_goroutines && h.go_goroutines.points) || [];
        self.currentGoro = Math.round(lastPoint(pts, self.currentGoro));
        drawChart(el, [{ name: 'go_goroutines', points: pts }], { fmtY: v => Math.round(v).toString() });
      }).catch(function () {});
      fetchJSON('/metrics/data?format=json').then(function (snaps) {
        (snaps || []).forEach(function (s) {
          if (s.name === 'go_goroutines') self.currentGoro = Math.round(s.value);
        });
      }).catch(function () {});
    }
  };
}

// --- histogram chart unit --------------------------------------------------------

// Bucket palette shared by the stacked-area chart and its legend swatches —
// one array, so a legend entry always matches its chart color.
var bucketColors = [
  'rgba(168, 85, 247, 0.7)',   // purple-500
  'rgba(139, 92, 246, 0.7)',   // violet-500
  'rgba(124, 58, 237, 0.7)',   // violet-600
  'rgba(109, 40, 217, 0.7)',   // violet-700
  'rgba(88, 28, 135, 0.7)',    // violet-900
  'rgba(192, 132, 252, 0.7)',  // purple-400
  'rgba(216, 180, 254, 0.7)',  // purple-300
];

// Histogram unit: one metric's bucket distribution over time. The unit's
// name arrives on the root element (data-name); the server rendered the
// legend bounds, this component colors them with the shared palette and
// draws the stacked area.
function histUnit() {
  return {
    name: '',
    init() {
      var root = this.$el;
      this.name = root.getAttribute('data-name');
      // Legend swatches take the palette color of their bucket index.
      var spans = root.querySelectorAll('.chart-legend-bucket span');
      spans.forEach(function (s, i) { s.style.color = bucketColors[i % bucketColors.length]; });
      var self = this;
      unitTicker(root, function () { self.refresh(); });
    },
    refresh() {
      var canvas = this.$el.querySelector('canvas');
      if (!canvas || !this.name) return;
      var self = this;
      unitHistory([this.name], canvas).then(function (h) {
        var series = (h && h[self.name]) || {};
        drawHistogram(canvas, series.points || [], series.histogram_bounds || [], effectiveDuration(canvas));
      }).catch(function () {});
    }
  };
}

// drawHistogram renders one histogram metric's stacked bucket-area chart onto
// its canvas. bounds order matches the per-point histogram_buckets index
// layout (server-normalized).
function drawHistogram(canvas, points, bounds, duration) {
  if (!canvas || !points.length) return;

  var ctx = canvas.getContext('2d');
  var rect = canvas.getBoundingClientRect();
  var W = rect.width, H = rect.height;

  // Handle high-DPI displays
  var dpr = window.devicePixelRatio || 1;
  canvas.width = W * dpr;
  canvas.height = H * dpr;
  ctx.scale(dpr, dpr);

  var pad = { top: 15, right: 20, bottom: 30, left: 45 };
  var cw = W - pad.left - pad.right;
  var ch = H - pad.top - pad.bottom;

  // Clear canvas
  ctx.clearRect(0, 0, W, H);

  // Find time range. A single-timestamp series (fresh process / sparse
  // traffic) has a zero-width x domain, which no tRange alone can widen
  // (t - tMin stays 0 for every vertex); anchor the domain at
  // [tMax - durSec, tMax] instead, so the point sits at the right edge
  // and the polygon and axis labels share one full-width domain.
  var tMin = Infinity, tMax = -Infinity;
  points.forEach(p => {
    tMin = Math.min(tMin, p.t);
    tMax = Math.max(tMax, p.t);
  });
  var dm = /^(\d+)([mhdw])$/.exec(duration || '');
  var durSec = dm ? dm[1] * { m: 60, h: 3600, d: 86400, w: 604800 }[dm[2]] : 0;
  if (duration === 'custom' && tfStartSec) durSec = Math.max(1, Math.floor(Date.now() / 1000) - tfStartSec);
  if (tMax === tMin) {
    tMin = tMax - (durSec || 1);
  }
  var tRange = tMax - tMin;

  // Find max bucket count across all buckets for Y-axis scaling
  var maxCount = 0;
  points.forEach(p => {
    if (p.histogram_buckets) {
      p.histogram_buckets.forEach(b => {
        maxCount = Math.max(maxCount, b.count);
      });
    }
  });
  if (maxCount === 0) maxCount = 1;

  // Helper functions
  function xP(t) { return pad.left + ((t - tMin) / tRange) * cw; }
  function yP(v) { return pad.top + ch - (v / maxCount) * ch; }

  // Draw stacked area chart for each bucket
  var numBuckets = bounds.length;
  for (var bucketIdx = 0; bucketIdx < numBuckets; bucketIdx++) {
    var color = bucketColors[bucketIdx % bucketColors.length];

    ctx.beginPath();
    ctx.moveTo(xP(tMin), yP(0));

    // Build the stacked area
    for (const pt of points) {
      if (!pt.histogram_buckets || !pt.histogram_buckets[bucketIdx]) continue;
      var cumulativeCount = 0;

      // Sum counts for this bucket and all below it
      for (var i = 0; i <= bucketIdx; i++) {
        if (pt.histogram_buckets[i]) {
          cumulativeCount += pt.histogram_buckets[i].count;
        }
      }
      ctx.lineTo(xP(pt.t), yP(cumulativeCount));
    }

    // Close the path
    ctx.lineTo(xP(tMax), yP(0));
    ctx.closePath();

    ctx.fillStyle = color;
    ctx.fill();
  }

  // Draw axes
  ctx.strokeStyle = '#64748b';
  ctx.lineWidth = 1;
  ctx.beginPath();
  ctx.moveTo(pad.left, pad.top);
  ctx.lineTo(pad.left, pad.top + ch);
  ctx.lineTo(pad.left + cw, pad.top + ch);
  ctx.stroke();

  // Draw Y-axis labels
  ctx.fillStyle = '#64748b';
  ctx.font = '10px ui-monospace, monospace';
  ctx.textAlign = 'right';
  ctx.textBaseline = 'middle';
  for (var n = 0; n <= 4; n++) {
    var v = Math.round(maxCount * (1 - n / 4));
    ctx.fillText(v.toString(), pad.left - 8, pad.top + (ch * n / 4));
  }

  // Draw X-axis labels (time)
  ctx.textAlign = 'center';
  ctx.textBaseline = 'top';
  var timeLabels = 5;
  for (var m = 0; m < timeLabels; m++) {
    var t = tMin + (tRange * m / (timeLabels - 1));
    var x = pad.left + (cw * m / (timeLabels - 1));
    var date = new Date(t * 1000);
    var label = date.toLocaleTimeString('en-US', { hour: '2-digit', minute: '2-digit', hour12: false });
    ctx.fillText(label, x, pad.top + ch + 8);
  }
}
