package observability

import (
	"context"
	"runtime/metrics"
	"sync"
	"time"

	"go.opentelemetry.io/otel/metric"
)

// runtimeSample maps a runtime/metrics key to the OTel instrument that
// reports it. Keys unsupported by the running Go version are skipped.
type runtimeSample struct {
	key        string
	name       string
	unit       string
	desc       string
	cumulative bool
}

var runtimeSamples = []runtimeSample{
	{"/sched/goroutines:goroutines", "go.goroutine.count", "{goroutine}", "Live goroutines. A steady climb usually means a leak (e.g. stuck WebSocket pumps).", false},
	{"/sched/gomaxprocs:threads", "go.processor.limit", "{thread}", "GOMAXPROCS.", false},
	{"/memory/classes/heap/objects:bytes", "go.memory.heap.used", "By", "Heap memory occupied by live and not-yet-swept objects.", false},
	{"/memory/classes/total:bytes", "go.memory.total", "By", "All memory mapped by the Go runtime.", false},
	{"/gc/heap/goal:bytes", "go.memory.gc.goal", "By", "Heap size target for the end of the current GC cycle.", false},
	{"/gc/heap/allocs:bytes", "go.memory.allocated", "By", "Cumulative bytes allocated on the heap (rate = allocation pressure).", true},
	{"/gc/heap/allocs:objects", "go.memory.allocations", "{allocation}", "Cumulative heap allocations.", true},
	{"/gc/cycles/total:gc-cycles", "go.gc.cycles", "{cycle}", "Cumulative completed GC cycles.", true},
	{"/cpu/classes/total:cpu-seconds", "go.cpu.time", "s", "Estimated cumulative CPU time available to Go code.", true},
	{"/cpu/classes/user:cpu-seconds", "go.cpu.user.time", "s", "Estimated cumulative CPU time spent running user Go code.", true},
	{"/cpu/classes/gc/total:cpu-seconds", "go.cpu.gc.time", "s", "Estimated cumulative CPU time spent in garbage collection.", true},
}

var runtimeOnce sync.Once

func startRuntimeMetrics() error {
	var startErr error
	runtimeOnce.Do(func() { startErr = registerRuntimeMetrics() })
	return startErr
}

func registerRuntimeMetrics() error {
	supported := make(map[string]metrics.ValueKind)
	for _, desc := range metrics.All() {
		supported[desc.Name] = desc.Kind
	}

	m := meter()
	samples := make([]metrics.Sample, 0, len(runtimeSamples))
	type binding struct {
		spec  runtimeSample
		int   metric.Int64Observable
		float metric.Float64Observable
	}
	bindings := make([]binding, 0, len(runtimeSamples))
	instruments := make([]metric.Observable, 0, len(runtimeSamples)+1)

	for _, spec := range runtimeSamples {
		kind, ok := supported[spec.key]
		if !ok || kind == metrics.KindFloat64Histogram || kind == metrics.KindBad {
			continue
		}
		b := binding{spec: spec}
		unit, desc := metric.WithUnit(spec.unit), metric.WithDescription(spec.desc)
		var err error
		switch {
		case kind == metrics.KindUint64 && spec.cumulative:
			b.int, err = m.Int64ObservableCounter(spec.name, unit, desc)
		case kind == metrics.KindUint64:
			b.int, err = m.Int64ObservableGauge(spec.name, unit, desc)
		case spec.cumulative:
			b.float, err = m.Float64ObservableCounter(spec.name, unit, desc)
		default:
			b.float, err = m.Float64ObservableGauge(spec.name, unit, desc)
		}
		if err != nil {
			return err
		}
		samples = append(samples, metrics.Sample{Name: spec.key})
		bindings = append(bindings, b)
		if b.int != nil {
			instruments = append(instruments, b.int)
		} else {
			instruments = append(instruments, b.float)
		}
	}

	startTime := time.Now()
	uptime, err := m.Float64ObservableGauge("process.uptime",
		metric.WithUnit("s"),
		metric.WithDescription("Seconds since the process started."))
	if err != nil {
		return err
	}
	instruments = append(instruments, uptime)

	var mu sync.Mutex
	_, err = m.RegisterCallback(func(_ context.Context, o metric.Observer) error {
		mu.Lock()
		defer mu.Unlock()
		metrics.Read(samples)
		for i, sample := range samples {
			b := bindings[i]
			switch sample.Value.Kind() {
			case metrics.KindUint64:
				o.ObserveInt64(b.int, int64(sample.Value.Uint64()))
			case metrics.KindFloat64:
				o.ObserveFloat64(b.float, sample.Value.Float64())
			}
		}
		o.ObserveFloat64(uptime, time.Since(startTime).Seconds())
		return nil
	}, instruments...)
	return err
}
