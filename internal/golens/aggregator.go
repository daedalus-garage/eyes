package golens

import (
	"context"
	"log"
	"sync"
	"time"
)

// aggregator maintains in-flight tumbling-window roll-ups. On each flush it
// computes count/sum/min/max per metric window and writes the result to the
// configured Storage, then starts a fresh window.
type aggregator struct {
	mu      sync.Mutex
	windows map[string]*window
	// lastHist holds the last-seen lifetime counter value per bucket for each
	// histogram metric, so windows record per-window deltas instead of
	// lifetime totals. State is tied to the *Metric instance so a
	// re-registered metric (always a fresh pointer) resets its baseline
	// instead of undercounting. Guarded by mu. Entries linger for evicted
	// metrics and the map grows one entry per distinct name ever seen — small
	// int64 maps only; cleaned up only if churn ever makes that a real cost.
	lastHist map[string]*histState
}

// histState pairs a metric's per-bucket last-seen lifetime counts with the
// instance they were observed on, so re-registration resets the baseline.
type histState struct {
	m    *Metric
	last map[float64]int64
}

type window struct {
	count            int64
	sum              float64
	min              float64
	max              float64
	start            time.Time
	histogramBuckets map[float64]int64 // histogram bucket counts (boundary -> count)
	// flushed marks a window whose store has landed: it is set before the
	// map entry is deleted, so a history read in that span stops seeing the
	// window here and reads the committed row from storage instead. Guarded
	// by a.mu.
	flushed bool
}

func newAggregator(_ Storage, _ time.Duration) *aggregator {
	return &aggregator{windows: make(map[string]*window), lastHist: make(map[string]*histState)}
}

func (a *aggregator) add(name string, v float64, m *Metric) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.windows[name]
	if !ok {
		w = &window{start: time.Now(), min: v, max: v, histogramBuckets: make(map[float64]int64)}
		a.windows[name] = w
	}
	if v < w.min {
		w.min = v
	}
	if v > w.max {
		w.max = v
	}
	w.count++
	w.sum += v

	// Capture histogram bucket counts for histogram metrics. Buckets hold the
	// window's delta (current lifetime value minus last-seen value), not the
	// lifetime total, so consecutive windows show the distribution evolve
	// instead of plateauing at the same growing totals.
	if m != nil && m.Type == HistogramType {
		m.value.mu.RLock()
		a.captureHistogramBuckets(name, w, m)
		m.value.mu.RUnlock()
	}
}

// captureHistogramBuckets records the window's per-bucket deltas for a
// histogram metric. Caller holds m.value.mu (read) and a.mu (write).
func (a *aggregator) captureHistogramBuckets(name string, w *window, m *Metric) {
	state := a.lastHist[name]
	if state == nil || state.m != m {
		// New metric or a re-registered one (fresh instance whose
		// counters restarted at 0): baseline from zero, all current
		// counts belong to this window.
		state = &histState{m: m, last: make(map[float64]int64)}
		a.lastHist[name] = state
	}
	apply := func(bound float64, cur int64) {
		delta := cur - state.last[bound]
		if delta < 0 {
			delta = cur // defensive: counter went backwards on this instance
		}
		state.last[bound] = cur
		w.histogramBuckets[bound] += delta
	}
	for bound, counter := range m.value.hist {
		apply(bound, counter.Load())
	}
	apply(histOverflowBound, m.value.overflow.Load())
}

// buckets converts the window's histogram counts to storage slice format.
func (w *window) buckets() []HistogramBucket {
	out := make([]HistogramBucket, 0, len(w.histogramBuckets))
	for bound, count := range w.histogramBuckets {
		out = append(out, HistogramBucket{UpperBound: bound, Count: count})
	}
	return out
}

// partial returns a snapshot of the metric's currently open (unflushed)
// window, if one exists, so history reads can include the in-flight point.
// A window already handed off to storage (flushed) is not served: the
// read's storage query carries it, and serving it here too would double the
// point.
func (a *aggregator) partial(name string) (AggregatedMetric, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	w, ok := a.windows[name]
	if !ok {
		return AggregatedMetric{}, false
	}
	if w.flushed {
		return AggregatedMetric{}, false
	}
	return AggregatedMetric{
		Name:             name,
		Count:            w.count,
		Sum:              w.sum,
		Min:              w.min,
		Max:              w.max,
		WindowStart:      w.start,
		WindowEnd:        time.Now(),
		HistogramBuckets: w.buckets(),
	}, true
}

// flushAll materializes every open window into the storage backend. There is
// exactly one flusher: add runs on the registry's loop goroutine (via
// process), and flushAll runs there too (the flush ticker and the shutdown
// flush) — or, when the loop was never started, on the closing caller with
// no loop to contend with. Adds and flushes are therefore never concurrent:
// windows are not mutated while a flush snapshots them, and a name deleted
// mid-flush cannot be re-created before the flush returns. The history read
// (partial, on HTTP handler goroutines) is the only concurrent actor. The
// hand-off is store, then flag, then delete: partial serves the window until
// the store lands, the flag (set alone under the lock, BEFORE the delete, so
// readers in that span observe it) stops partial, and the delete retires the
// entry. HistoryAgg snapshots partial BEFORE querying storage, so a partial
// miss orders the query after the completed store, and its dedup folds a
// window that both sources still carry into a single point — one of the two
// sources always serves the window. The dedup matches by window span, which
// is exact where the backend preserves timestamps (memory) and approximate
// at second resolution (sqlite): a sub-second window whose span does not
// cross a second boundary can still reach the fold twice if a read lands in
// the flag-to-delete span. A failed store leaves the flag unset and the
// window in place for the next flush to retry.
func (a *aggregator) flushAll(r *Registry) {
	a.mu.Lock()
	wins := make(map[string]*window, len(a.windows))
	for name, w := range a.windows {
		wins[name] = w
	}
	a.mu.Unlock()

	if len(wins) == 0 {
		return
	}
	now := time.Now()
	ctx := r.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	for name, w := range wins {
		a.mu.Lock()
		agg := AggregatedMetric{
			Name:             name,
			Count:            w.count,
			Sum:              w.sum,
			Min:              w.min,
			Max:              w.max,
			WindowStart:      w.start,
			WindowEnd:        now,
			HistogramBuckets: w.buckets(),
		}
		a.mu.Unlock()
		if err := r.storage.Store(ctx, agg); err != nil {
			if r.debug {
				log.Printf("[golens] storage flush failed for %s: %v", name, err)
			}
			// The window stays unflagged and in a.windows: reads keep
			// seeing it and the next flush retries.
			continue
		}
		// Flag before deleting so the flag is observable while the entry is
		// still in the map: a reader in that span skips the window here and
		// picks it up from storage instead of counting it twice. Two
		// critical sections, not one: in one section the flag would be
		// invisible to every reader (it retires the entry atomically with
		// its own setting) and suppress nothing.
		a.mu.Lock()
		w.flushed = true
		a.mu.Unlock()
		a.mu.Lock()
		delete(a.windows, name)
		a.mu.Unlock()
	}
}
