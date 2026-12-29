package webhook

import (
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

var latencyBuckets = []float64{0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 1.0}

// Metrics 用标准库实现 Prometheus 文本格式的指标暴露，便于离线构建；
// 生产环境可平滑替换为 prometheus/client_golang。
type Metrics struct {
	total       atomic.Int64
	allowed     atomic.Int64
	denied      atomic.Int64
	durationSum atomic.Uint64
	buckets     []atomic.Int64
	byKind      sync.Map
}

func NewMetrics() *Metrics {
	return &Metrics{buckets: make([]atomic.Int64, len(latencyBuckets))}
}

func (m *Metrics) Record(kind string, allowed bool, d time.Duration) {
	m.total.Add(1)
	if allowed {
		m.allowed.Add(1)
	} else {
		m.denied.Add(1)
	}
	secs := d.Seconds()
	m.durationSum.Add(uint64(d.Nanoseconds()))
	for i, b := range latencyBuckets {
		if secs <= b {
			m.buckets[i].Add(1)
		}
	}
	key := fmt.Sprintf("%s|%t", kind, allowed)
	counter, _ := m.byKind.LoadOrStore(key, &atomic.Int64{})
	counter.(*atomic.Int64).Add(1)
}

func (m *Metrics) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		fmt.Fprintln(w, "# HELP guard_admission_requests_total Total admission reviews handled.")
		fmt.Fprintln(w, "# TYPE guard_admission_requests_total counter")
		fmt.Fprintf(w, "guard_admission_requests_total %d\n", m.total.Load())
		fmt.Fprintln(w, "# HELP guard_admission_allowed_total Allowed admission reviews.")
		fmt.Fprintln(w, "# TYPE guard_admission_allowed_total counter")
		fmt.Fprintf(w, "guard_admission_allowed_total %d\n", m.allowed.Load())
		fmt.Fprintln(w, "# HELP guard_admission_denied_total Denied admission reviews.")
		fmt.Fprintln(w, "# TYPE guard_admission_denied_total counter")
		fmt.Fprintf(w, "guard_admission_denied_total %d\n", m.denied.Load())

		fmt.Fprintln(w, "# HELP guard_admission_by_kind_total Admission reviews by kind and decision.")
		fmt.Fprintln(w, "# TYPE guard_admission_by_kind_total counter")
		m.byKind.Range(func(k, v interface{}) bool {
			parts := splitKey(k.(string))
			fmt.Fprintf(w, "guard_admission_by_kind_total{kind=%q,allowed=%q} %d\n", parts[0], parts[1], v.(*atomic.Int64).Load())
			return true
		})

		fmt.Fprintln(w, "# HELP guard_admission_duration_seconds Admission review latency in seconds.")
		fmt.Fprintln(w, "# TYPE guard_admission_duration_seconds histogram")
		var cumulative int64
		for i, b := range latencyBuckets {
			cumulative += m.buckets[i].Load()
			fmt.Fprintf(w, "guard_admission_duration_seconds_bucket{le=%q} %d\n", formatFloat(b), cumulative)
		}
		fmt.Fprintf(w, "guard_admission_duration_seconds_bucket{le=\"+Inf\"} %d\n", m.total.Load())
		fmt.Fprintf(w, "guard_admission_duration_seconds_sum %f\n", float64(m.durationSum.Load())/1e9)
		fmt.Fprintf(w, "guard_admission_duration_seconds_count %d\n", m.total.Load())
	})
}

func splitKey(s string) [2]string {
	for i := 0; i < len(s); i++ {
		if s[i] == '|' {
			return [2]string{s[:i], s[i+1:]}
		}
	}
	return [2]string{s, "true"}
}

func formatFloat(f float64) string {
	return fmt.Sprintf("%g", f)
}
