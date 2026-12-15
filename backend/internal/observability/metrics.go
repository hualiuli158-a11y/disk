package observability

import (
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// DiskMetrics 暴露与 disk-java 完全对齐的 Prometheus 业务指标，便于 Grafana 统一监控与双版本压测对比。
type DiskMetrics struct {
	uploadTotal          *prometheus.CounterVec
	storagePutDuration   prometheus.Histogram
	dlqReplayTotal       *prometheus.CounterVec
	metadataCacheTotal   *prometheus.CounterVec
	downloadNotModified  prometheus.Counter
}

var defaultMetrics = NewDiskMetrics(prometheus.DefaultRegisterer)

func Default() *DiskMetrics {
	return defaultMetrics
}

func NewDiskMetrics(reg prometheus.Registerer) *DiskMetrics {
	factory := promauto.With(reg)
	return &DiskMetrics{
		uploadTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "disk_upload_total",
			Help: "Total number of file upload attempts partitioned by result and instant mode.",
		}, []string{"result", "instant"}),
		storagePutDuration: factory.NewHistogram(prometheus.HistogramOpts{
			Name:    "disk_storage_put_duration_seconds",
			Help:    "Duration of writing object payloads to the storage backend.",
			Buckets: prometheus.DefBuckets,
		}),
		dlqReplayTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "disk_dlq_replay_total",
			Help: "Total number of DLQ storage cleanup replay attempts partitioned by outcome.",
		}, []string{"outcome"}),
		metadataCacheTotal: factory.NewCounterVec(prometheus.CounterOpts{
			Name: "disk_metadata_cache_total",
			Help: "Metadata cache lookup outcomes (l1_hit, l2_hit, miss).",
		}, []string{"result"}),
		downloadNotModified: factory.NewCounter(prometheus.CounterOpts{
			Name: "disk_download_not_modified_total",
			Help: "Total number of download requests served with HTTP 304 Not Modified.",
		}),
	}
}

func (m *DiskMetrics) RecordUpload(success bool, instant bool) {
	if m == nil {
		return
	}
	res := "failure"
	if success {
		res = "success"
	}
	m.uploadTotal.WithLabelValues(res, strconv.FormatBool(instant)).Inc()
}

func (m *DiskMetrics) ObserveStoragePut(d time.Duration) {
	if m == nil {
		return
	}
	m.storagePutDuration.Observe(d.Seconds())
}

func (m *DiskMetrics) RecordDLQReplay(outcome string) {
	if m == nil {
		return
	}
	m.dlqReplayTotal.WithLabelValues(outcome).Inc()
}

func (m *DiskMetrics) RecordMetadataCache(outcome string) {
	if m == nil {
		return
	}
	m.metadataCacheTotal.WithLabelValues(outcome).Inc()
}

func (m *DiskMetrics) RecordDownloadNotModified() {
	if m == nil {
		return
	}
	m.downloadNotModified.Inc()
}
