// Package telemetry holds fleetd's Prometheus metrics (docs/spec.md section 14).
//
// Each control plane gets its own Metrics with its own registry (not the global default one), so
// several fleetd instances in one test process don't collide. All methods are safe on a nil
// *Metrics, so components work unchanged when metrics are off.
package telemetry

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Metrics are fleetd's metrics.
type Metrics struct {
	Registry         *prometheus.Registry
	devices          *prometheus.GaugeVec
	leaseWait        prometheus.Histogram
	leases           *prometheus.CounterVec
	recoveries       *prometheus.CounterVec
	recoveryDuration *prometheus.HistogramVec
}

// New creates and registers the metrics. connected reports how many agents are connected now; it is
// read at scrape time (a GaugeFunc), so it can never drift from the real registry.
func New(connected func() int) *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		devices: prometheus.NewGaugeVec(prometheus.GaugeOpts{
			Name: "fleetd_devices", Help: "Devices per state and model (refreshed from Postgres).",
		}, []string{"state", "model"}),
		leaseWait: prometheus.NewHistogram(prometheus.HistogramOpts{
			Name: "fleetd_lease_wait_seconds", Help: "Time a successful Reserve took, including waiting for a free device.",
			Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 300},
		}),
		leases: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleetd_leases_total", Help: "Reserve calls by result (ok, no_device, invalid, error).",
		}, []string{"result"}),
		recoveries: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "fleetd_recovery_total", Help: "Finished Recover commands by fixing step and resulting state.",
		}, []string{"step", "result"}),
		recoveryDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "fleetd_recovery_duration_seconds", Help: "Duration of Recover commands by fixing step.",
			Buckets: []float64{.1, .5, 1, 2.5, 5, 10, 30, 60, 120, 300, 600, 1200},
		}, []string{"step"}),
	}
	m.Registry.MustRegister(m.devices, m.leaseWait, m.leases, m.recoveries, m.recoveryDuration,
		prometheus.NewGaugeFunc(prometheus.GaugeOpts{
			Name: "fleetd_agent_connected", Help: "Agents with an open Connect stream.",
		}, func() float64 { return float64(connected()) }),
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	)
	return m
}

// Handler serves /metrics.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}

// ObserveReserve records one Reserve call. result is ok, no_device, invalid or error.
func (m *Metrics) ObserveReserve(result string, took time.Duration) {
	if m == nil {
		return
	}
	m.leases.WithLabelValues(result).Inc()
	if result == "ok" {
		m.leaseWait.Observe(took.Seconds())
	}
}

// ObserveRecovery records a finished Recover. step is the agent's recovery_step ("none", "reboot",
// ...); result is the resulting state (AVAILABLE, QUARANTINED, ...) or "error".
func (m *Metrics) ObserveRecovery(step, result string, took time.Duration) {
	if m == nil {
		return
	}
	if step == "" {
		step = "unknown"
	}
	m.recoveries.WithLabelValues(step, result).Inc()
	m.recoveryDuration.WithLabelValues(step).Observe(took.Seconds())
}

// RefreshDevices sets fleetd_devices from one GROUP BY query. Reset first, so a (state, model) pair
// that no longer has devices disappears instead of keeping its old value.
func (m *Metrics) RefreshDevices(ctx context.Context, pool *pgxpool.Pool) error {
	rows, err := pool.Query(ctx, `SELECT state, model, count(*) FROM devices GROUP BY state, model`)
	if err != nil {
		return err
	}
	defer rows.Close()
	type row struct {
		state, model string
		n            int64
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.state, &r.model, &r.n); err != nil {
			return err
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	m.devices.Reset()
	for _, r := range all {
		m.devices.WithLabelValues(r.state, r.model).Set(float64(r.n))
	}
	return nil
}

// RunDeviceRefresh refreshes fleetd_devices every interval until ctx ends.
func (m *Metrics) RunDeviceRefresh(ctx context.Context, pool *pgxpool.Pool, interval time.Duration, log *slog.Logger) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := m.RefreshDevices(ctx, pool); err != nil && ctx.Err() == nil {
			log.Warn("refresh device metrics failed", "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
