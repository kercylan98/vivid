package actor

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

type gossipMeasurementSample struct {
	Mode       string            `json:"mode"`
	Nodes      int               `json:"nodes"`
	Seconds    float64           `json:"seconds"`
	Counters   map[string]uint64 `json:"counters"`
	Allocated  uint64            `json:"allocated_bytes"`
	HeapBefore uint64            `json:"heap_before_bytes"`
	HeapAfter  uint64            `json:"heap_after_bytes"`
	Goroutines int               `json:"goroutines"`
}

// TestGossipMeasurements 显式运行稳定成员的真实本机 TCP/UDP 对照，窗口内不主动采集节点。
// 不含业务流量、Raft、TLS、外部网络故障或物理多机开销，不能作为集群容量结论。
func TestGossipMeasurements(t *testing.T) {
	output := os.Getenv("VIVID_GOSSIP_MEASUREMENT_REPORT")
	if output == "" {
		t.Skip("set VIVID_GOSSIP_MEASUREMENT_REPORT for local TCP/UDP measurements")
	}
	report := struct {
		Toolchain string                    `json:"toolchain"`
		Platform  string                    `json:"platform"`
		MaxProcs  int                       `json:"max_procs"`
		Scope     string                    `json:"scope"`
		Samples   []gossipMeasurementSample `json:"samples"`
	}{Toolchain: runtime.Version(), Platform: runtime.GOOS + "/" + runtime.GOARCH, MaxProcs: runtime.GOMAXPROCS(0),
		Scope: "One process; stable local TCP/UDP membership only; 200ms interval, fanout 5; no polling during each 2s window; no Raft, TLS or application traffic"}
	for _, nodes := range []int{5, 20} {
		for _, udp := range []bool{false, true} {
			mode := "tcp"
			if udp {
				mode = "hybrid"
			}
			t.Run(fmt.Sprintf("%s-%d", mode, nodes), func(t *testing.T) {
				var systems []*System
				var collectors []*metrics.DefaultMetrics
				t.Cleanup(func() {
					for i := len(systems) - 1; i >= 0; i-- {
						require.NoError(t, systems[i].Stop(3*time.Second))
					}
				})
				for index := range nodes {
					address := admissionSystemAddress(t)
					clusterOptions := []vivid.ActorSystemClusterOption{
						vivid.WithActorSystemClusterName("gossip-measurement"),
						vivid.WithActorSystemClusterLaunchDelay(0),
					}
					if index > 0 {
						clusterOptions = append(clusterOptions, vivid.WithActorSystemClusterSeeds(systems[0].Ref().GetAddress()))
					}
					if udp {
						clusterOptions = append(clusterOptions, vivid.WithActorSystemClusterGossipUDP(&vivid.ClusterGossipUDPOptions{Key: bytes.Repeat([]byte{19}, 32)}))
					}
					collector := metrics.NewDefaultMetrics()
					system := NewSystem(vivid.WithActorSystemLogger(log.NewTextLogger(log.WithLevel(log.LevelError))),
						vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(collector),
						vivid.WithActorSystemRemoting(address), vivid.WithActorSystemClusterOptions(clusterOptions...))
					systems = append(systems, system)
					collectors = append(collectors, collector)
					require.NoError(t, system.Start())
				}
				require.Eventually(t, func() bool {
					for _, system := range systems {
						snapshot, err := system.clusterSnapshot(time.Second).Result()
						if err != nil || snapshot.Len() != nodes {
							return false
						}
						for _, member := range snapshot.Members() {
							if member.Status != vivid.ClusterMemberStatusUp {
								return false
							}
						}
					}
					return true
				}, 12*time.Second, 50*time.Millisecond, "all members must converge before measurement")
				time.Sleep(1200 * time.Millisecond)
				sampleCounters := func() map[string]uint64 {
					result := make(map[string]uint64)
					for _, collector := range collectors {
						snapshot := collector.Snapshot()
						for _, name := range []string{metrics.MessagesProcessedTotalCounter, metrics.RemotingEnvelopSentTotalCounter,
							metrics.RemotingBytesSentTotalCounter, "gossip_udp_sent_total", "gossip_udp_received_total",
							"gossip_udp_bytes_sent_total", "gossip_udp_bytes_received_total", "gossip_full_repairs_total", "gossip_udp_dropped_total"} {
							result[name] += snapshot.CounterOrZero(name)
						}
						result[metrics.DeathLetterTotalCounter] += snapshot.CounterOrZero(metrics.DeathLetterTotalCounter)
					}
					return result
				}
				for range 3 {
					before := sampleCounters()
					var memBefore, memAfter runtime.MemStats
					runtime.ReadMemStats(&memBefore)
					started := time.Now()
					time.Sleep(2 * time.Second)
					seconds := time.Since(started).Seconds()
					runtime.ReadMemStats(&memAfter)
					after := sampleCounters()
					for name, value := range before {
						require.GreaterOrEqual(t, after[name], value)
						after[name] -= value
					}
					require.Positive(t, after[metrics.RemotingEnvelopSentTotalCounter], "reliable checks continue in both modes")
					if udp {
						require.Positive(t, after["gossip_udp_received_total"])
					}
					report.Samples = append(report.Samples, gossipMeasurementSample{Mode: mode, Nodes: nodes, Seconds: seconds,
						Counters: after, Allocated: memAfter.TotalAlloc - memBefore.TotalAlloc,
						HeapBefore: memBefore.HeapAlloc, HeapAfter: memAfter.HeapAlloc, Goroutines: runtime.NumGoroutine()})
				}
			})
		}
	}
	data, err := json.MarshalIndent(report, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(output, append(data, '\n'), 0600))
}
