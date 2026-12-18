package actor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"reflect"
	"runtime"
	runtimemetrics "runtime/metrics"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/kercylan98/vivid/pkg/ves"
	"github.com/stretchr/testify/require"
)

// transportPacket 使用真实源 Actor 与目标 Actor，避免临时 Ask 引用改变分流身份。
type transportPacket struct {
	Flow, Sequence uint64
	Data           []byte
}

type transportRun struct {
	until time.Time
	done  chan transportFlowResult
}

type transportFinish struct{}

type transportFlowResult struct {
	Flow      uint64  `json:"flow"`
	Attempted uint64  `json:"attempted"`
	Confirmed uint64  `json:"confirmed"`
	Unknown   uint64  `json:"unknown"`
	Invalid   uint64  `json:"invalid"`
	RTT       []int64 `json:"rtt_nanoseconds"`
}

type transportSource struct {
	flow     uint64
	target   vivid.ActorRef
	data     []byte
	sequence uint64
	started  time.Time
	run      *transportRun
	result   transportFlowResult
}

func (s *transportSource) OnReceive(ctx vivid.ActorContext) {
	switch message := ctx.Message().(type) {
	case *transportRun:
		s.run, s.result = message, transportFlowResult{Flow: s.flow}
		s.send(ctx)
	case *transportPacket:
		if s.run == nil {
			return
		}
		if message.Flow != s.flow || message.Sequence != s.sequence || !bytes.Equal(message.Data, s.data) {
			s.result.Invalid++
			s.finish()
			return
		}
		s.result.Confirmed++
		s.result.RTT = append(s.result.RTT, time.Since(s.started).Nanoseconds())
		if time.Now().Before(s.run.until) {
			s.send(ctx)
		} else {
			s.finish()
		}
	case transportFinish:
		if s.run != nil {
			s.result.Unknown = s.result.Attempted - s.result.Confirmed
			s.finish()
		}
	}
}

func (s *transportSource) send(ctx vivid.ActorContext) {
	s.sequence++
	s.result.Attempted++
	s.started = time.Now()
	ctx.Tell(s.target, &transportPacket{Flow: s.flow, Sequence: s.sequence, Data: s.data})
}

func (s *transportSource) finish() {
	s.run.done <- s.result
	s.run = nil
}

type transportResource struct {
	Seconds    float64             `json:"seconds"`
	HeapBytes  uint64              `json:"heap_alloc_bytes"`
	Allocated  uint64              `json:"total_alloc_bytes"`
	GC         uint32              `json:"gc_cycles"`
	Goroutines int                 `json:"goroutines"`
	Pending    int64               `json:"endpoint_pending_envelopes"`
	Metrics    []map[string]uint64 `json:"remoting_counters"`
	RuntimeCPU map[string]float64  `json:"runtime_cpu_seconds"`
}

type transportScenario struct {
	Name            string                `json:"name"`
	Sample          int                   `json:"sample"`
	Flows           int                   `json:"flows"`
	Targets         int                   `json:"targets_per_direction"`
	Bidirectional   bool                  `json:"bidirectional"`
	Bytes           []int                 `json:"flow_payload_bytes"`
	Seconds         float64               `json:"seconds"`
	Attempted       uint64                `json:"attempted"`
	Confirmed       uint64                `json:"confirmed"`
	Unknown         uint64                `json:"unknown"`
	Invalid         uint64                `json:"invalid"`
	OrderErrors     uint64                `json:"target_order_errors"`
	Failed          uint64                `json:"send_failed"`
	Rejected        uint64                `json:"admission_rejected"`
	RejectedByError map[string]uint64     `json:"rejection_errors"`
	Rate            float64               `json:"confirmed_per_second"`
	P50             int64                 `json:"rtt_p50_nanoseconds"`
	P95             int64                 `json:"rtt_p95_nanoseconds"`
	P99             int64                 `json:"rtt_p99_nanoseconds"`
	Results         []transportFlowResult `json:"flows_results"`
	Resources       []transportResource   `json:"resources"`
}

// TestRemotingTransportMeasurements 仅显式启用；每流最多一条在途，RTT 包含双向编解码、TCP、邮箱与业务核对。
// 全量样本不等于生产延迟分布，进程级指标也不表示单连接独占资源。
func TestRemotingTransportMeasurements(t *testing.T) {
	output := os.Getenv("VIVID_REMOTING_BENCHMARK_REPORT")
	if output == "" {
		t.Skip("set VIVID_REMOTING_BENCHMARK_REPORT to run real TCP measurements")
	}
	duration := 2 * time.Second
	if value := os.Getenv("VIVID_REMOTING_BENCHMARK_DURATION"); value != "" {
		var err error
		duration, err = time.ParseDuration(value)
		require.NoError(t, err)
		require.GreaterOrEqual(t, duration, 100*time.Millisecond)
		require.LessOrEqual(t, duration, time.Minute)
	}
	repetitions := 3
	if value := os.Getenv("VIVID_REMOTING_BENCHMARK_SAMPLES"); value != "" {
		var err error
		repetitions, err = strconv.Atoi(value)
		require.NoError(t, err)
		require.GreaterOrEqual(t, repetitions, 1)
		require.LessOrEqual(t, repetitions, 10)
	}
	options := vivid.NewActorSystemRemotingOptions()
	configured := os.Getenv("VIVID_REMOTING_BENCHMARK_OPTIONS")
	if configured != "" {
		var keys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal([]byte(configured), &keys))
		for key := range keys {
			_, exists := reflect.TypeOf(options).FieldByName(key)
			require.True(t, exists, "unknown remoting option %s", key)
		}
		require.NoError(t, json.Unmarshal([]byte(configured), &options))
	}
	definitions := []struct {
		name                  string
		bytes, flows, targets int
		mixed, bidirectional  bool
	}{
		{"small-distributed", 64, 64, 64, false, false},
		{"medium-distributed", 4096, 64, 64, false, false},
		{"large-distributed", 65536, 16, 16, false, false},
		{"mixed-distributed", 64, 64, 64, true, false},
		{"small-concentrated", 64, 64, 1, false, false},
		{"small-bidirectional", 64, 64, 32, false, true},
	}
	report := struct {
		Schema    string                           `json:"schema"`
		Label     string                           `json:"label"`
		Toolchain string                           `json:"toolchain"`
		Platform  string                           `json:"platform"`
		MaxProcs  int                              `json:"max_procs"`
		Duration  float64                          `json:"requested_seconds_per_sample"`
		Samples   int                              `json:"samples_per_scenario"`
		Options   vivid.ActorSystemRemotingOptions `json:"options"`
		Scenarios []transportScenario              `json:"scenarios"`
	}{Schema: "vivid/remoting-transport/v1", Label: os.Getenv("VIVID_REMOTING_BENCHMARK_LABEL"), Toolchain: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, MaxProcs: runtime.GOMAXPROCS(0), Duration: duration.Seconds(), Samples: repetitions, Options: options}
	for _, definition := range definitions {
		if filter := os.Getenv("VIVID_REMOTING_BENCHMARK_FILTER"); filter != "" && !strings.Contains(definition.name, filter) {
			continue
		}
		for sample := range repetitions {
			t.Run(fmt.Sprintf("%s/%d", definition.name, sample), func(t *testing.T) {
				result := measureTransport(t, definition.name, sample, definition.bytes, definition.flows, definition.targets, definition.mixed, definition.bidirectional, duration, options)
				report.Scenarios = append(report.Scenarios, result)
				t.Logf("confirmed=%d seconds=%.3f rate=%.1f p50=%s p99=%s unknown=%d failed=%d", result.Confirmed, result.Seconds, result.Rate, time.Duration(result.P50), time.Duration(result.P99), result.Unknown, result.Failed)
				require.Zero(t, result.Unknown)
				require.Zero(t, result.Invalid)
				require.Zero(t, result.OrderErrors)
				require.Greater(t, result.Confirmed, uint64(0))
			})
		}
	}
	require.NotEmpty(t, report.Scenarios)
	encoded, err := json.Marshal(report)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(output, append(encoded, '\n'), 0600))
}

func measureTransport(t *testing.T, name string, sample, size, flows, targets int, mixed, bidirectional bool, duration time.Duration, options vivid.ActorSystemRemotingOptions) transportScenario {
	t.Helper()
	result := transportScenario{Name: name, Sample: sample, Flows: flows, Targets: targets, Bidirectional: bidirectional, RejectedByError: make(map[string]uint64)}
	var systems []*System
	var targetRefs [2][]vivid.ActorRef
	var orderErrors atomic.Uint64
	var rejectedMu sync.Mutex
	var rejected atomic.Uint64
	rejectionErrors := make(map[string]uint64)
	for range 2 {
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		address := listener.Addr().String()
		require.NoError(t, listener.Close())
		system := NewSystem(vivid.WithActorSystemRemoting(address), vivid.WithActorSystemRemotingOptions(options), vivid.WithActorSystemLogger(log.NewSilentLogger()), vivid.WithActorSystemEnableMetrics(true),
			vivid.WithActorSystemMessageRegister(vivid.MessageRegisterFN(func(registry vivid.MessageRegistry) {
				registry.RegisterMessageWithEncoderAndDecoder("transport-measurement", new(transportPacket), vivid.MessageEncoderFN(func(w *vivid.Writer, message any) error {
					packet := message.(*transportPacket)
					w.Write(packet.Flow, packet.Sequence, packet.Data)
					return w.Err()
				}), vivid.MessageDecoderFN(func(r *vivid.Reader, message any) error {
					packet := message.(*transportPacket)
					return r.Read(&packet.Flow, &packet.Sequence, &packet.Data)
				}))
			})))
		system.eventStream = &retryEventStream{EventStream: system.eventStream, observe: func(_ vivid.EventStreamContext, event vivid.Message) {
			// 具体错误以事件原样计数，发送失败也可能来自准入以外的连接或编码问题。
			if rejection, ok := event.(ves.RemotingEnvelopSendFailedEvent); ok && (errors.Is(rejection.Error, vivid.ErrorRemotingPendingEnvelopsFull) || errors.Is(rejection.Error, vivid.ErrorRemotingTotalPendingEnvelopsFull)) {
				rejected.Add(1)
				rejectedMu.Lock()
				rejectionErrors[rejection.Error.Error()]++
				rejectedMu.Unlock()
			}
		}}
		require.NoError(t, system.Start())
		t.Cleanup(func() { require.NoError(t, system.Stop(5*time.Second)) })
		systems = append(systems, system)
	}
	for side, system := range systems {
		for target := range targets {
			last := make(map[uint64]uint64)
			ref, err := system.ActorOf(vivid.ActorFN(func(ctx vivid.ActorContext) {
				if packet, ok := ctx.Message().(*transportPacket); ok {
					if packet.Sequence != last[packet.Flow]+1 {
						orderErrors.Add(1)
					}
					last[packet.Flow] = packet.Sequence
					ctx.Reply(packet)
				}
			}), vivid.WithActorName(fmt.Sprintf("transport-target-%d", target)))
			require.NoError(t, err)
			targetRefs[side] = append(targetRefs[side], ref)
		}
	}
	type flowRef struct {
		system *System
		ref    vivid.ActorRef
	}
	var sources []flowRef
	for flow := range flows {
		side := 0
		if bidirectional {
			side = flow % 2
		}
		payloadSize := size
		if mixed && flow%16 == 0 {
			payloadSize = 65536
		}
		result.Bytes = append(result.Bytes, payloadSize)
		targetIndex := flow
		if bidirectional {
			targetIndex = flow / 2
		}
		source := &transportSource{flow: uint64(flow + 1), target: targetRefs[1-side][targetIndex%targets], data: bytes.Repeat([]byte{byte(flow + 1)}, payloadSize)}
		ref, err := systems[side].ActorOf(source, vivid.WithActorName(fmt.Sprintf("transport-source-%d", flow)))
		require.NoError(t, err)
		sources = append(sources, flowRef{systems[side], ref})
	}
	run := func(until time.Time) []transportFlowResult {
		done := make(chan transportFlowResult, flows)
		for _, source := range sources {
			source.system.Tell(source.ref, &transportRun{until: until, done: done})
		}
		timeout := time.NewTimer(time.Until(until) + 2*time.Second)
		defer timeout.Stop()
		var values []transportFlowResult
		forced := false
		for len(values) < flows {
			select {
			case value := <-done:
				values = append(values, value)
			case <-timeout.C:
				if forced {
					t.Fatal("local source actors did not finish after the measurement deadline")
				}
				forced = true
				for _, source := range sources {
					source.system.Tell(source.ref, transportFinish{})
				}
				timeout.Reset(2 * time.Second)
			}
		}
		return values
	}
	// 预热也完成所有流，正式计时不包含拨号或未完成的预热请求。
	for _, warm := range run(time.Now().Add(200 * time.Millisecond)) {
		require.Zero(t, warm.Unknown)
		require.Zero(t, warm.Invalid)
	}
	beforeFailed := uint64(0)
	for _, system := range systems {
		beforeFailed += system.Metrics().Snapshot().CounterOrZero(metrics.RemotingEnvelopSendFailedTotalCounter)
	}
	started := time.Now()
	result.Resources = append(result.Resources, transportResourceSnapshot(systems, started))
	var sampleMu sync.Mutex
	stopped := make(chan struct{})
	joined := make(chan struct{})
	go func() {
		defer close(joined)
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopped:
				return
			case <-ticker.C:
				value := transportResourceSnapshot(systems, started)
				sampleMu.Lock()
				result.Resources = append(result.Resources, value)
				sampleMu.Unlock()
			}
		}
	}()
	result.Results = run(started.Add(duration))
	result.Seconds = time.Since(started).Seconds()
	close(stopped)
	<-joined
	result.Resources = append(result.Resources, transportResourceSnapshot(systems, started))
	var latencies []int64
	for _, flow := range result.Results {
		result.Attempted += flow.Attempted
		result.Confirmed += flow.Confirmed
		result.Unknown += flow.Unknown
		result.Invalid += flow.Invalid
		latencies = append(latencies, flow.RTT...)
	}
	sort.Slice(result.Results, func(i, j int) bool { return result.Results[i].Flow < result.Results[j].Flow })
	sort.Slice(latencies, func(i, j int) bool { return latencies[i] < latencies[j] })
	if len(latencies) > 0 {
		result.P50 = latencies[(len(latencies)-1)*50/100]
		result.P95 = latencies[(len(latencies)-1)*95/100]
		result.P99 = latencies[(len(latencies)-1)*99/100]
	}
	result.Rate = float64(result.Confirmed) / result.Seconds
	result.OrderErrors = orderErrors.Load()
	result.Rejected = rejected.Load()
	rejectedMu.Lock()
	for message, count := range rejectionErrors {
		result.RejectedByError[message] = count
	}
	rejectedMu.Unlock()
	for _, system := range systems {
		result.Failed += system.Metrics().Snapshot().CounterOrZero(metrics.RemotingEnvelopSendFailedTotalCounter)
	}
	result.Failed -= beforeFailed
	return result
}

func transportResourceSnapshot(systems []*System, started time.Time) transportResource {
	var memory runtime.MemStats
	runtime.ReadMemStats(&memory)
	value := transportResource{Seconds: time.Since(started).Seconds(), HeapBytes: memory.HeapAlloc, Allocated: memory.TotalAlloc, GC: memory.NumGC, Goroutines: runtime.NumGoroutine(), RuntimeCPU: make(map[string]float64)}
	for _, system := range systems {
		snapshot := system.Metrics().Snapshot()
		counters := make(map[string]uint64)
		for name, count := range snapshot.Counters {
			if strings.HasPrefix(name, "remoting_") {
				counters[name] = count
			}
		}
		value.Metrics = append(value.Metrics, counters)
		value.Pending += snapshot.GaugeOrZero(metrics.RemotingPendingEnvelopsGauge)
	}
	cpu := []runtimemetrics.Sample{{Name: "/cpu/classes/user:cpu-seconds"}, {Name: "/cpu/classes/gc/total:cpu-seconds"}, {Name: "/cpu/classes/scavenge/total:cpu-seconds"}}
	runtimemetrics.Read(cpu)
	for _, metric := range cpu {
		if metric.Value.Kind() == runtimemetrics.KindFloat64 {
			value.RuntimeCPU[metric.Name] = metric.Value.Float64()
		}
	}
	return value
}
