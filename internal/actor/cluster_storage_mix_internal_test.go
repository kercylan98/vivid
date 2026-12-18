package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/metrics"
	"github.com/stretchr/testify/require"
)

// 测试包装只延迟真实持久化返回后的发布边界，不替换 WAL 或跳过 Sync。
// 它模拟持久化完成变慢，不代表操作系统或存储设备的延迟模型。
type storageMixMetrics struct {
	*metrics.DefaultMetrics
	delay atomic.Int64
	waits atomic.Uint64
}

type storageMixHistogram struct {
	metrics.Histogram
	owner *storageMixMetrics
}

func (m *storageMixMetrics) Histogram(name string) metrics.Histogram {
	h := m.DefaultMetrics.Histogram(name)
	if name == metrics.CoordinationStorageDurationSecondsHistogram {
		return storageMixHistogram{Histogram: h, owner: m}
	}
	return h
}

func (h storageMixHistogram) Observe(value float64) {
	h.Histogram.Observe(value)
	if delay := time.Duration(h.owner.delay.Load()); delay > 0 {
		h.owner.waits.Add(1)
		time.Sleep(delay)
	}
}

type storageMixSeries struct {
	Confirmed  int     `json:"confirmed"`
	Unknown    int     `json:"unknown"`
	Failed     int     `json:"failed"`
	ReadChecks int     `json:"read_checks"`
	Samples    []int64 `json:"latency_nanoseconds"`
}

func (s *storageMixSeries) writeFailure(err error) {
	if errors.Is(err, vivid.ErrorClusterStoreOutcomeUnknown) || errors.Is(err, vivid.ErrorVirtualOutcomeUnknown) ||
		errors.Is(err, vivid.ErrorFutureTimeout) || errors.Is(err, context.DeadlineExceeded) {
		s.Unknown++
	} else {
		s.Failed++
	}
}

func TestStorageMix_OutcomeClassification(t *testing.T) {
	series := new(storageMixSeries)
	for _, err := range []error{vivid.ErrorClusterStoreOutcomeUnknown, vivid.ErrorVirtualOutcomeUnknown, vivid.ErrorFutureTimeout, context.DeadlineExceeded} {
		series.writeFailure(fmt.Errorf("operation: %w", err))
	}
	for _, err := range []error{vivid.ErrorClusterStoreCapacity, vivid.ErrorVirtualRouteUnavailable, fmt.Errorf("actor save: rejected")} {
		series.writeFailure(err)
	}
	require.Equal(t, 4, series.Unknown)
	require.Equal(t, 3, series.Failed)
}

type storageMixPhase struct {
	Name    string                       `json:"name"`
	Seconds float64                      `json:"seconds"`
	Series  map[string]*storageMixSeries `json:"series"`
}

type storageMixResource struct {
	Phase       string `json:"phase"`
	HeapAlloc   uint64 `json:"heap_alloc_bytes"`
	HeapObjects uint64 `json:"heap_objects"`
	Goroutines  int    `json:"goroutines"`
	WALBytes    int64  `json:"wal_bytes"`
}

type storageMixReport struct {
	StoragePolicy            vivid.ClusterStorageOptions `json:"storage_policy"`
	PrefillBytes             int                         `json:"prefill_bytes"`
	Records                  int                         `json:"records"`
	ValueBytes               int                         `json:"value_bytes"`
	Operations               int                         `json:"operations_per_kind_per_phase"`
	DelayMilliseconds        int                         `json:"delay_milliseconds"`
	SyntheticCompletionWaits uint64                      `json:"synthetic_persistence_completion_waits"`
	PersistenceCalls         uint64                      `json:"persistence_calls"`
	Compactions              int                         `json:"compactions"`
	Restarts                 int                         `json:"original_wal_restarts"`
	Takeovers                int                         `json:"automatic_takeovers"`
	AuditedRecords           int                         `json:"audited_records"`
	AuditedActors            int                         `json:"audited_actors"`
	Phases                   []storageMixPhase           `json:"phases"`
	Resources                []storageMixResource        `json:"resources"`
	ElapsedSeconds           float64                     `json:"elapsed_seconds"`
}

func storageMixInteger(t *testing.T, name string, fallback, minimum, maximum int) int {
	t.Helper()
	value := fallback
	if raw := os.Getenv(name); raw != "" {
		var err error
		value, err = strconv.Atoi(raw)
		require.NoError(t, err, name)
	}
	require.GreaterOrEqual(t, value, minimum, name)
	require.LessOrEqual(t, value, maximum, name)
	return value
}

// TestClusterAcceptance_StorageMix 把三类操作放到同一 TCP/WAL 组内，测量共享资源竞争。
// 逐阶段有限样本仅用于定位部署成本，不证明吞吐上限、尾延迟保证或物理断电安全。
func TestClusterAcceptance_StorageMix(t *testing.T) {
	if os.Getenv("VIVID_STORAGE_MIX_ACCEPTANCE") != "1" {
		t.Skip("通过 scripts/validate.ps1 -Mode StorageMix 显式运行混合存储验收")
	}
	report := storageMixReport{
		Records:           storageMixInteger(t, "VIVID_STORAGE_MIX_RECORDS", 128, 1, 32768),
		ValueBytes:        storageMixInteger(t, "VIVID_STORAGE_MIX_VALUE_BYTES", 4096, 64, 1<<20),
		Operations:        storageMixInteger(t, "VIVID_STORAGE_MIX_OPERATIONS", 16, 4, 4096),
		DelayMilliseconds: storageMixInteger(t, "VIVID_STORAGE_MIX_DELAY_MS", 10, 1, 100),
	}
	report.StoragePolicy = vivid.ClusterStorageOptions{
		Bytes:   storageMixInteger(t, "VIVID_STORAGE_MIX_CAPACITY_BYTES", 16<<20, 1, 128<<20),
		Entries: max(1<<15, report.Records+8),
	}.Effective()
	require.NoError(t, report.StoragePolicy.Validate())
	key := func(index int) string { return fmt.Sprintf("record-%05d", index) }
	for i := 0; i < report.Records; i++ {
		encoded, err := clusterstore.BusinessKey("storage-mix", key(i))
		require.NoError(t, err)
		report.PrefillBytes += len(encoded) + report.ValueBytes
	}
	require.LessOrEqual(t, report.PrefillBytes, report.StoragePolicy.Bytes, "预填包含命名空间前缀、键与值，超出 StorageMixCapacityBytes")
	started := time.Now()
	defer func() {
		report.ElapsedSeconds = time.Since(started).Seconds()
		data, err := json.Marshal(report)
		require.NoError(t, err)
		t.Logf("VIVID_STORAGE_MIX_REPORT %s", data)
	}()
	n := newRaftRuntimeConfigurationTuned(t, false, nil,
		clusterstore.RaftConfig{GroupID: "runtime", Voters: []uint64{1, 2, 3}, Storage: report.StoragePolicy}, true, nil)
	t.Cleanup(func() {
		for id, system := range n.systems {
			if !system.requestsStopped() {
				require.NoError(t, system.Stop(3*time.Second))
			}
			delete(n.systems, id)
		}
	})
	members := make(map[uint64]string, 3)
	for id := uint64(1); id <= 3; id++ {
		require.NoError(t, n.systems[id].Stop(3*time.Second))
		members[id] = n.refs[id].GetAddress()
		n.refs[id], _ = NewRef(members[id], "/@coordination")
	}
	collectors := make(map[uint64]*storageMixMetrics)
	var allCollectors []*storageMixMetrics
	// 使用现有公开 Metrics 注入点安装测试延迟，恢复始终打开原 WAL。
	startCoordinator := func(id uint64) {
		collector := &storageMixMetrics{DefaultMetrics: metrics.NewDefaultMetrics()}
		collectors[id] = collector
		allCollectors = append(allCollectors, collector)
		o := coordinationTestConfig{GroupID: "runtime", NodeID: id, Members: members, Path: n.paths[id],
			HeartbeatInterval: 20 * time.Millisecond, ElectionMin: time.Second, ElectionMax: 2 * time.Second}
		s := NewSystem(vivid.WithActorSystemLogger(&loggerProbe{}), vivid.WithActorSystemRemoting(n.backends[id], members[id]),
			testCoordinationOption(o), vivid.WithActorSystemEnableMetrics(true), vivid.WithActorSystemMetrics(collector),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterStorage(report.StoragePolicy), vivid.WithActorSystemClusterSeeds(members[1]), vivid.WithActorSystemClusterBootstrap(id == 1),
				vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond)))
		n.systems[id] = s
		require.NoError(t, s.Start())
		n.refs[id] = s.coordinationRef
		require.NoError(t, s.clusterReady(3*time.Second).Wait())
	}
	for id := uint64(1); id <= 3; id++ {
		startCoordinator(id)
	}
	n.leader(t, 1, 2, 3)
	options := virtualClusterTestOptions{GroupID: "runtime", Members: members, Timeout: 2 * time.Second,
		HeartbeatInterval: 150 * time.Millisecond, FailureTimeout: 750 * time.Millisecond}
	provider := virtualActorTestFactory(func(string, string) vivid.Actor { return new(acceptanceLoadActor) })
	startBusiness := func(id uint64, host bool) *System {
		return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
			testVirtualRoutingOption(options)(s.options)
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterStorage(report.StoragePolicy),
				vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond))(s.options)
			s.options.RemotingCodec = acceptanceLoadCodec{}
			if host {
				s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
			}
			s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
			s.cluster.storeError = s.cluster.initializeStore()
			require.NoError(t, s.cluster.storeError)
		})
	}
	hosts := []*System{startBusiness(4, true), startBusiness(5, true)}
	caller := startBusiness(6, false)
	for _, host := range hosts {
		require.NoError(t, host.virtualCoordinator.cluster.client.session.ensure(context.Background()))
	}
	waitPlacementMembers(t, caller, hosts[0].Ref().GetAddress(), hosts[1].Ref().GetAddress())
	store := caller.Cluster().Store("storage-mix")
	type sharedModel struct {
		value    []byte
		revision vivid.ClusterStoreRevision
	}
	shared := make([]sharedModel, report.Records)
	for i := range shared {
		data := bytes.Repeat([]byte{'0'}, report.ValueBytes)
		copy(data, fmt.Sprintf("initial/%d/", i))
		revision, err := store.Create(context.Background(), key(i), data)
		require.NoError(t, err, "预填记录 %d；请求规模必须适配当前组容量", i)
		shared[i] = sharedModel{value: data, revision: revision}
	}
	actorCount := min(8, report.Records)
	refs := make([]vivid.ActorRef, actorCount)
	states := make([]acceptanceLoadState, actorCount)
	actorRequest := func(index int, message string) (acceptanceLoadReply, error) {
		var reply acceptanceLoadReply
		value, err := caller.Ask(refs[index], message, 4*time.Second).Result()
		if err != nil {
			return reply, err
		}
		data, ok := value.([]byte)
		if !ok {
			return reply, fmt.Errorf("unexpected actor reply %T", value)
		}
		if err := json.Unmarshal(data, &reply); err != nil {
			return reply, err
		}
		if reply.Error != "" {
			return reply, fmt.Errorf("actor save: %s", reply.Error)
		}
		return reply, nil
	}
	for i := range refs {
		refs[i] = caller.Cluster().VirtualRef("worker", fmt.Sprintf("mix-%d", i))
		reply, err := actorRequest(i, "write:initial")
		require.NoError(t, err)
		states[i] = (acceptanceLoadState{}).next("initial")
		require.Equal(t, states[i], reply.State)
	}
	sample := func(phase string) {
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		resource := storageMixResource{Phase: phase, HeapAlloc: memory.HeapAlloc, HeapObjects: memory.HeapObjects, Goroutines: runtime.NumGoroutine()}
		for _, path := range n.paths {
			stat, err := os.Stat(path)
			require.NoError(t, err)
			resource.WALBytes += stat.Size()
		}
		report.Resources = append(report.Resources, resource)
	}
	sample("prefilled")
	var sequence atomic.Uint64
	writeShared := func(series *storageMixSeries) error {
		for operation := 0; operation < report.Operations; operation++ {
			index := operation % len(shared)
			model := &shared[index]
			next := bytes.Repeat([]byte{'1'}, report.ValueBytes)
			copy(next, fmt.Sprintf("operation/%d/", sequence.Add(1)))
			start := time.Now()
			revision, err := store.CompareAndSwap(context.Background(), key(index), model.revision, next)
			series.Samples = append(series.Samples, time.Since(start).Nanoseconds())
			if err == nil {
				model.value, model.revision = next, revision
				series.Confirmed++
				continue
			}
			// 原操作永不重发；只读确定旧或本次新值，再生成新操作编号。
			series.writeFailure(err)
			deadline := time.Now().Add(12 * time.Second)
			for {
				record, readErr := store.Get(context.Background(), key(index))
				if readErr == nil {
					if !record.Exists || !bytes.Equal(record.Value, model.value) && !bytes.Equal(record.Value, next) {
						return fmt.Errorf("shared state lost/duplicated: key=%s", key(index))
					}
					model.value, model.revision = record.Value, record.Revision
					series.ReadChecks++
					break
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("shared outcome could not be read: %w (write: %v)", readErr, err)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		return nil
	}
	writeActor := func(series *storageMixSeries) error {
		for operation := 0; operation < report.Operations; operation++ {
			index := operation % len(refs)
			id := fmt.Sprintf("operation/%d", sequence.Add(1))
			next := states[index].next(id)
			start := time.Now()
			reply, err := actorRequest(index, "write:"+id)
			series.Samples = append(series.Samples, time.Since(start).Nanoseconds())
			if err == nil {
				if reply.State != next {
					return fmt.Errorf("actor %d invalid acknowledged state", index)
				}
				states[index] = next
				series.Confirmed++
				continue
			}
			// 业务保存返回的字符串错误属于已收到的失败答复，不冒充协议结果未知。
			series.writeFailure(err)
			deadline := time.Now().Add(12 * time.Second)
			for {
				reply, readErr := actorRequest(index, "read")
				if readErr == nil {
					if reply.State != states[index] && reply.State != next {
						return fmt.Errorf("actor %d lost/duplicated state", index)
					}
					states[index] = reply.State
					series.ReadChecks++
					break
				}
				if time.Now().After(deadline) {
					return fmt.Errorf("actor %d outcome could not be read: %w", index, readErr)
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		return nil
	}
	validateOwnership := func(series *storageMixSeries) error {
		client := caller.virtualCoordinator.cluster.client
		for operation := 0; operation < report.Operations; operation++ {
			start := time.Now()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			ownership, exists, err := client.lookup(ctx, virtualKey{"worker", fmt.Sprintf("mix-%d", operation%len(refs))})
			if err == nil && exists {
				err = client.validate(ctx, ownership)
			}
			cancel()
			series.Samples = append(series.Samples, time.Since(start).Nanoseconds())
			if err == nil && exists {
				series.Confirmed++
			} else {
				// 归属复核为只读操作，不存在写入结果未知。
				series.Failed++
			}
		}
		return nil
	}
	runPhase := func(name string, maintenance func() error) {
		phase := storageMixPhase{Name: name, Series: make(map[string]*storageMixSeries)}
		start := time.Now()
		var group sync.WaitGroup
		errors := make(chan error, 4)
		for kind, operation := range map[string]func(*storageMixSeries) error{
			"shared_store_write": writeShared, "actor_state_save": writeActor, "ownership_check": validateOwnership,
		} {
			series := &storageMixSeries{}
			phase.Series[kind] = series
			group.Go(func() { errors <- operation(series) })
		}
		if maintenance != nil {
			group.Go(func() { errors <- maintenance() })
		}
		group.Wait()
		close(errors)
		for err := range errors {
			require.NoError(t, err, name)
		}
		phase.Seconds = time.Since(start).Seconds()
		for kind, series := range phase.Series {
			require.Len(t, series.Samples, report.Operations, "%s/%s", name, kind)
			require.Equal(t, len(series.Samples), series.Confirmed+series.Unknown+series.Failed, "%s/%s outcomes", name, kind)
			require.Positive(t, series.Confirmed, "%s/%s must actually complete", name, kind)
		}
		report.Phases = append(report.Phases, phase)
		sample(name)
	}
	runPhase("baseline", nil)
	for _, collector := range collectors {
		collector.delay.Store(int64(time.Duration(report.DelayMilliseconds) * time.Millisecond))
	}
	runPhase("slow_persistence", nil)
	for _, collector := range collectors {
		collector.delay.Store(0)
		report.SyntheticCompletionWaits += collector.waits.Load()
	}
	require.Positive(t, report.SyntheticCompletionWaits, "必须实际经过真实持久化完成边界")
	runPhase("persistence_recovered", nil)
	runPhase("compaction", func() error {
		for id := uint64(1); id <= 3; id++ {
			value, err := n.systems[id].Ask(n.refs[id], clusterstore.RaftRuntimeCompact{}, 10*time.Second).Result()
			if err != nil {
				return err
			}
			if err := value.(clusterstore.RaftRuntimeResult).Err; err != nil {
				return err
			}
			report.Compactions++
		}
		return nil
	})
	leader := n.leader(t, 1, 2, 3)
	require.NoError(t, n.systems[leader].Stop(3*time.Second))
	var majority []uint64
	for id := uint64(1); id <= 3; id++ {
		if id != leader {
			majority = append(majority, id)
		}
	}
	n.leader(t, majority...)
	runPhase("coordinator_stopped", nil)
	startCoordinator(leader)
	report.Restarts++
	n.leader(t, 1, 2, 3)
	runPhase("coordinator_recovered", nil)
	before, err := caller.lookupVirtualActorOwnership("worker", "mix-0").Result()
	require.NoError(t, err)
	isolated := uint64(4)
	if before.OwnerAddress == hosts[1].Ref().GetAddress() {
		isolated = 5
	}
	n.partition(isolated)
	runPhase("host_partition", nil)
	after, err := caller.lookupVirtualActorOwnership("worker", "mix-0").Result()
	require.NoError(t, err)
	require.NotEqual(t, before.OwnerAddress, after.OwnerAddress)
	require.Greater(t, after.Generation, before.Generation)
	report.Takeovers++
	n.partition()
	runPhase("host_recovered", nil)
	for i, model := range shared {
		record, err := store.Get(context.Background(), key(i))
		require.NoError(t, err)
		require.True(t, record.Exists)
		require.Equal(t, model.value, record.Value, key(i))
		require.Equal(t, model.revision, record.Revision, key(i))
		report.AuditedRecords++
	}
	for i := range states {
		reply, err := actorRequest(i, "read")
		require.NoError(t, err)
		require.Equal(t, states[i], reply.State)
		report.AuditedActors++
	}
	for _, collector := range allCollectors {
		snapshot, _ := collector.Snapshot().Histogram(metrics.CoordinationStorageDurationSecondsHistogram)
		report.PersistenceCalls += snapshot.Count
	}
	require.Positive(t, report.PersistenceCalls)
	// 输出中的样本保留原始顺序；图表自行计算中位数，不把少量样本包装成 P99。
	for _, phase := range report.Phases {
		for _, series := range phase.Series {
			require.False(t, slices.ContainsFunc(series.Samples, func(value int64) bool { return value < 0 }))
		}
	}
}
