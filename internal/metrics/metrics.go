// Package metrics exposes instance resource usage to Prometheus.
package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"

	"github.com/mythicalltd/feathernest/internal/manager"
)

var labels = []string{"instance", "engine", "server"}

var (
	descUp       = prometheus.NewDesc("feathernest_instance_up", "1 when the instance container is running.", labels, nil)
	descHealthy  = prometheus.NewDesc("feathernest_instance_healthy", "1 when the instance health check passes.", labels, nil)
	descCPU      = prometheus.NewDesc("feathernest_instance_cpu_percent", "CPU usage as a percentage of one core.", labels, nil)
	descCPULimit = prometheus.NewDesc("feathernest_instance_cpu_limit_percent", "CPU limit as a percentage of one core (0 = unlimited).", labels, nil)
	descMem      = prometheus.NewDesc("feathernest_instance_memory_bytes", "Memory in use.", labels, nil)
	descMemLimit = prometheus.NewDesc("feathernest_instance_memory_limit_bytes", "Memory limit.", labels, nil)
	descDisk     = prometheus.NewDesc("feathernest_instance_disk_bytes", "Disk space used by the data volume.", labels, nil)
	descDiskLim  = prometheus.NewDesc("feathernest_instance_disk_limit_bytes", "Disk limit of the data volume.", labels, nil)
	descRx       = prometheus.NewDesc("feathernest_instance_network_rx_bytes_total", "Bytes received.", labels, nil)
	descTx       = prometheus.NewDesc("feathernest_instance_network_tx_bytes_total", "Bytes sent.", labels, nil)
	descBackups  = prometheus.NewDesc("feathernest_instance_backups", "Completed backups kept for the instance.", labels, nil)
	descCount    = prometheus.NewDesc("feathernest_instances", "Instances hosted on this node.", nil, nil)
)

type collector struct{ m *manager.Manager }

func (collector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{descUp, descHealthy, descCPU, descCPULimit, descMem, descMemLimit, descDisk, descDiskLim, descRx, descTx, descBackups, descCount} {
		ch <- d
	}
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

func (c collector) Collect(ch chan<- prometheus.Metric) {
	insts := c.m.List("")
	stats := c.m.AllStats()
	ch <- prometheus.MustNewConstMetric(descCount, prometheus.GaugeValue, float64(len(insts)))
	for _, inst := range insts {
		lv := []string{inst.ID, inst.Engine, inst.ServerUUID}
		s := stats[inst.ID]
		backups := 0
		for _, b := range inst.Backups {
			if b.Completed {
				backups++
			}
		}
		ch <- prometheus.MustNewConstMetric(descUp, prometheus.GaugeValue, b2f(s.Status == "running"), lv...)
		ch <- prometheus.MustNewConstMetric(descHealthy, prometheus.GaugeValue, b2f(s.Health == "healthy"), lv...)
		ch <- prometheus.MustNewConstMetric(descCPU, prometheus.GaugeValue, s.CPUPercent, lv...)
		ch <- prometheus.MustNewConstMetric(descCPULimit, prometheus.GaugeValue, float64(inst.Limits.CPU), lv...)
		ch <- prometheus.MustNewConstMetric(descMem, prometheus.GaugeValue, float64(s.MemoryBytes), lv...)
		ch <- prometheus.MustNewConstMetric(descMemLimit, prometheus.GaugeValue, float64(inst.Limits.Memory*1024*1024), lv...)
		ch <- prometheus.MustNewConstMetric(descDisk, prometheus.GaugeValue, float64(s.DiskBytes), lv...)
		ch <- prometheus.MustNewConstMetric(descDiskLim, prometheus.GaugeValue, float64(inst.Limits.Disk*1024*1024), lv...)
		ch <- prometheus.MustNewConstMetric(descRx, prometheus.CounterValue, float64(s.NetRxBytes), lv...)
		ch <- prometheus.MustNewConstMetric(descTx, prometheus.CounterValue, float64(s.NetTxBytes), lv...)
		ch <- prometheus.MustNewConstMetric(descBackups, prometheus.GaugeValue, float64(backups), lv...)
	}
}

// Registry returns a registry with the instance collector and Go runtime
// metrics.
func Registry(m *manager.Manager) *prometheus.Registry {
	r := prometheus.NewRegistry()
	r.MustRegister(collector{m: m}, collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))
	return r
}
