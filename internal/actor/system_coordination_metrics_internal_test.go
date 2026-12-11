package actor

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

func TestSystem_CoordinationStorageMetrics(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		t.Run(map[bool]string{false: "disabled", true: "enabled"}[enabled], func(t *testing.T) {
			collector := metrics.NewDefaultMetrics()
			address := admissionSystemAddress(t)
			o := coordinationTestOptions(filepath.Join(t.TempDir(), "node.wal"), address)
			s := publicVirtualSystem(t, address, testCoordinationOption(o), vivid.WithActorSystemEnableMetrics(enabled), vivid.WithActorSystemMetrics(collector))
			waitCoordinationLeader(t, s)
			ref, err := NewRef(address, "/"+coordinationActorName)
			require.NoError(t, err)
			result, err := s.Ask(ref, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "saved", Value: []byte("one")}}, time.Second).Result()
			require.NoError(t, err)
			require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
			snapshot := collector.Snapshot()
			duration, exists := snapshot.Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
			require.Equal(t, enabled, exists)
			if enabled {
				require.GreaterOrEqual(t, duration.Count, uint64(2))
				require.Zero(t, snapshot.GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
				require.Zero(t, snapshot.CounterOrZero(metrics.CoordinationStorageFailedTotalCounter))
				// 压缩切换 WAL 后，持久化观测仍由同一存储包装提供。
				compacted, err := s.Ask(ref, clusterstore.RaftRuntimeCompact{}, time.Second).Result()
				require.NoError(t, err)
				require.NoError(t, compacted.(clusterstore.RaftRuntimeResult).Err)
				after, _ := collector.Snapshot().Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
				require.Greater(t, after.Count, duration.Count)
				result, err = s.Ask(ref, clusterstore.RaftRuntimeExecute{Command: clusterstore.Command{Operation: clusterstore.Put, Key: "saved", Value: []byte("two")}}, time.Second).Result()
				require.NoError(t, err)
				require.NoError(t, result.(clusterstore.RaftRuntimeExecution).Err)
				latest, _ := collector.Snapshot().Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
				require.Greater(t, latest.Count, after.Count)
			}
			require.NoError(t, s.Stop(3*time.Second))
			require.Zero(t, collector.Snapshot().GaugeOrZero(metrics.CoordinationStorageInProgressGauge))
		})
	}
}
