package actor

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/log"
	"github.com/stretchr/testify/require"
)

// 每个身份由一个写入者维护完整状态链，不重发写入，也不依赖业务去重。
type shardingMixActor struct {
	state   acceptanceLoadState
	padding string
	save    vivid.VirtualStateSaver
}

type shardingMixState struct {
	State   acceptanceLoadState `json:"state"`
	Padding string              `json:"padding"`
}

func (a *shardingMixActor) OnRestoreVirtualState(data []byte, save vivid.VirtualStateSaver) error {
	a.save = save
	if len(data) == 0 {
		return nil
	}
	var stored shardingMixState
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	if stored.Padding != a.padding {
		return fmt.Errorf("unexpected restored padding")
	}
	a.state = stored.State
	return nil
}

func (a *shardingMixActor) OnReceive(ctx vivid.ActorContext) {
	message, ok := ctx.Message().(string)
	if !ok {
		return
	}
	reply := acceptanceLoadReply{State: a.state}
	if strings.HasPrefix(message, "write:") {
		next := a.state.next(strings.TrimPrefix(message, "write:"))
		data, err := json.Marshal(shardingMixState{State: next, Padding: a.padding})
		if err == nil {
			err = a.save(data)
		}
		if err != nil {
			reply.Error = err.Error()
		} else {
			a.state, reply.State = next, next
		}
	} else if message != "read" {
		reply.Error = "unknown operation"
	}
	data, _ := json.Marshal(reply)
	ctx.Reply(data)
}

type shardingMixShard struct {
	ID     int                          `json:"id"`
	Series map[string]*storageMixSeries `json:"series"`
}
type shardingMixPhase struct {
	Name    string             `json:"name"`
	Seconds float64            `json:"seconds"`
	Shards  []shardingMixShard `json:"shards"`
}
type shardingMixResource struct {
	Phase          string `json:"phase"`
	HeapAlloc      uint64 `json:"heap_alloc_bytes"`
	HeapObjects    uint64 `json:"heap_objects"`
	Goroutines     int    `json:"goroutines"`
	WALBytes       int64  `json:"wal_bytes"`
	DiskOtherBytes int64  `json:"disk_other_bytes"`
}
type shardingMixRecovery struct {
	Name     string  `json:"name"`
	Scope    string  `json:"scope"`
	Shard    int     `json:"shard"`
	Seconds  float64 `json:"seconds"`
	Replicas int     `json:"replicas"`
}
type shardingMixObservation struct {
	Phase       string `json:"phase"`
	Shard       int    `json:"shard"`
	Check       any    `json:"check"`
	Observation any    `json:"observation,omitempty"`
	Error       string `json:"error,omitempty"`
}
type shardingMixReport struct {
	Shards            int                         `json:"shards"`
	Replicas          int                         `json:"replicas_per_shard"`
	Layout            string                      `json:"layout"`
	Records           int                         `json:"records_per_shard"`
	ValueBytes        int                         `json:"value_bytes"`
	StatePaddingBytes int                         `json:"state_padding_bytes"`
	Operations        int                         `json:"operations_per_kind_per_healthy_shard_phase"`
	StoragePolicy     vivid.ClusterStorageOptions `json:"storage_policy"`
	PrefillBytes      []int                       `json:"prefill_bytes_per_shard"`
	Phases            []shardingMixPhase          `json:"phases"`
	Resources         []shardingMixResource       `json:"resources"`
	Recoveries        []shardingMixRecovery       `json:"recoveries"`
	Observations      []shardingMixObservation    `json:"observations"`
	Compactions       int                         `json:"compactions"`
	Restarts          int                         `json:"original_wal_restarts"`
	AuditedRecords    int                         `json:"audited_records"`
	AuditedActors     int                         `json:"audited_actors"`
	ElapsedSeconds    float64                     `json:"elapsed_seconds"`
}

// TestClusterAcceptance_ShardingMix 在显式入口下测量独立分片的混合业务与恢复成本。
// 单进程 TCP/WAL 模型与有限样本不证明容量上限、尾延迟保证或真实地域、物理断电行为。
func TestClusterAcceptance_ShardingMix(t *testing.T) {
	if os.Getenv("VIVID_SHARDING_MIX_ACCEPTANCE") != "1" {
		t.Skip("通过 scripts/validate.ps1 -Mode ShardingMix 显式运行")
	}
	report := shardingMixReport{
		Shards:            storageMixInteger(t, "VIVID_SHARDING_MIX_SHARDS", 2, 1, 4),
		Replicas:          storageMixInteger(t, "VIVID_SHARDING_MIX_REPLICAS", 3, 1, 3),
		Records:           storageMixInteger(t, "VIVID_SHARDING_MIX_RECORDS", 32, 1, 4096),
		ValueBytes:        storageMixInteger(t, "VIVID_SHARDING_MIX_VALUE_BYTES", 4096, 64, 1<<20),
		StatePaddingBytes: storageMixInteger(t, "VIVID_SHARDING_MIX_STATE_BYTES", 1024, 64, 60<<10),
		Operations:        storageMixInteger(t, "VIVID_SHARDING_MIX_OPERATIONS", 8, 1, 1024),
		Layout:            "disjoint-replica-sets",
	}
	require.Contains(t, []int{1, 3}, report.Replicas)
	report.StoragePolicy = vivid.ClusterStorageOptions{Bytes: storageMixInteger(t, "VIVID_SHARDING_MIX_CAPACITY_BYTES", 16<<20, 1, 128<<20)}.Effective()
	require.NoError(t, report.StoragePolicy.Validate())
	started := time.Now()
	defer func() {
		report.ElapsedSeconds = time.Since(started).Seconds()
		data, err := json.Marshal(report)
		require.NoError(t, err)
		t.Logf("VIVID_SHARDING_MIX_REPORT %s", data)
	}()
	total := report.Shards * report.Replicas
	voters := make([]uint64, total)
	for i := range voters {
		voters[i] = uint64(i + 1)
	}
	n := newRaftRuntimeConfigurationAnchored(t, false, nil, clusterstore.RaftConfig{GroupID: "sharding-mix", Voters: voters}, true)
	members := make(map[uint64]string, total)
	directories := make(map[uint64]string, total)
	declaration := vivid.ClusterShardingOptions{Shards: make([]vivid.ClusterShardOptions, report.Shards), DataCenters: make(map[uint64]string, total)}
	for id := uint64(1); id <= uint64(total); id++ {
		require.NoError(t, n.systems[id].Stop(5*time.Second))
		members[id] = n.refs[id].GetAddress()
		directories[id] = t.TempDir()
		shard := int(id-1) / report.Replicas
		declaration.Shards[shard].Voters = append(declaration.Shards[shard].Voters, id)
		declaration.DataCenters[id] = fmt.Sprintf("region-%d", shard)
	}
	startReplica := func(id uint64, create bool) {
		local := declaration
		local.NodeID, local.Path, local.Create = id, directories[id], create
		system := NewSystem(vivid.WithActorSystemLogger(log.NewSilentLogger()), vivid.WithActorSystemRemoting(n.backends[id], members[id]),
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterName("sharding-mix"), vivid.WithActorSystemClusterCoordinationMembers(members),
				vivid.WithActorSystemClusterSharding(local), vivid.WithActorSystemClusterStorage(report.StoragePolicy), vivid.WithActorSystemClusterBootstrap(id == 1),
				vivid.WithActorSystemClusterSeeds(members[1]), vivid.WithActorSystemClusterLaunchDelay(0), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond),
				vivid.WithActorSystemClusterGracefulShutdownTimeout(100*time.Millisecond)))
		n.systems[id] = system
		require.NoError(t, system.Start())
	}
	for id := uint64(1); id <= uint64(total); id++ {
		startReplica(id, true)
	}
	options := virtualClusterTestOptions{GroupID: "sharding-mix", Members: members, Timeout: 3 * time.Second, HeartbeatInterval: 250 * time.Millisecond, FailureTimeout: 5 * time.Second}
	provider := virtualActorTestFactory(func(string, string) vivid.Actor {
		return &shardingMixActor{padding: strings.Repeat("s", report.StatePaddingBytes)}
	})
	business := func(id uint64, host bool) *System {
		return newRemoteControlSystemAt(t, n, id, nil, func(s *System) {
			testVirtualRoutingOption(options)(s.options)
			vivid.WithActorSystemClusterOptions(vivid.WithActorSystemClusterSharding(declaration), vivid.WithActorSystemClusterStorage(report.StoragePolicy), vivid.WithActorSystemClusterGossipInterval(50*time.Millisecond))(s.options)
			s.options.RemotingCodec = acceptanceLoadCodec{}
			if host {
				s.options.VirtualActors = map[string]vivid.VirtualActorRegistration{"worker": virtualRegistrationForTest("worker", provider)}
			}
			s.virtualCoordinator.clusterError = s.initializeVirtualCluster()
			s.cluster.storeError = s.cluster.initializeStore()
			require.NoError(t, s.virtualCoordinator.clusterError)
			require.NoError(t, s.cluster.storeError)
		})
	}
	host, caller := business(uint64(total+1), true), business(uint64(total+2), false)
	waitPlacementMembers(t, caller, host.Ref().GetAddress())
	waitShard := func(shard int) {
		require.Eventually(t, func() bool {
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			value, err := caller.cluster.stores[shard].call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, "mix-ready")
			return err == nil && value.Record().Err == nil && value.Record().Index > 0
		}, 10*time.Second, 20*time.Millisecond, "分片%d须完成真实多数派读取", shard)
	}
	for shard := range report.Shards {
		waitShard(shard)
		require.NoError(t, host.virtualShards[shard].cluster.client.session.ensure(context.Background()))
	}
	management, err := NewClusterManagement(caller)
	require.NoError(t, err)
	stoppedNodes := make(map[uint64]bool)
	observe := func(phase string, unavailable int) {
		for shard := range report.Shards {
			selected, err := management.Shard(uint32(shard))
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			check, checkErr := selected.Check(ctx)
			cancel()
			entry := shardingMixObservation{Phase: phase, Shard: shard, Check: check}
			if shard == unavailable {
				require.Error(t, checkErr)
				require.Equal(t, "unavailable", check.State, "本地仍有 Leader 也不能替代多数派读取")
			} else {
				require.NoError(t, checkErr)
				require.Equal(t, "available", check.State)
			}
			for _, id := range declaration.Shards[shard].Voters {
				if stoppedNodes[id] {
					continue
				}
				local, err := NewClusterManagement(n.systems[id])
				require.NoError(t, err)
				local, err = local.Shard(uint32(shard))
				require.NoError(t, err)
				value, err := local.Observe(2 * time.Second).Result()
				if err != nil {
					entry.Error = err.Error()
				} else {
					entry.Observation = value
				}
				break
			}
			report.Observations = append(report.Observations, entry)
		}
	}
	keys := make([][]string, report.Shards)
	names := make([]string, report.Shards)
	for i, needed := 0, report.Shards*report.Records; needed > 0; i++ {
		key := fmt.Sprintf("record-%06d", i)
		shard := int(logicalShard(report.Shards, "store", "sharding-mix", key))
		if len(keys[shard]) < report.Records {
			keys[shard] = append(keys[shard], key)
			needed--
		}
	}
	for i, needed := 0, report.Shards; needed > 0; i++ {
		name := fmt.Sprintf("actor-%d", i)
		shard := int(logicalShard(report.Shards, "actor", "worker", name))
		if names[shard] == "" {
			names[shard] = name
			needed--
		}
	}
	type sharedModel struct {
		value    []byte
		revision vivid.ClusterStoreRevision
		pending  []byte
	}
	shared := make([][]sharedModel, report.Shards)
	states := make([]acceptanceLoadState, report.Shards)
	pendingStates := make([]*acceptanceLoadState, report.Shards)
	store := caller.Cluster().Store("sharding-mix")
	report.PrefillBytes = make([]int, report.Shards)
	actorRequest := func(shard int, message string) (acceptanceLoadReply, error) {
		var reply acceptanceLoadReply
		value, err := caller.Ask(caller.Cluster().VirtualRef("worker", names[shard]), message, 4*time.Second).Result()
		if err != nil {
			return reply, err
		}
		data, ok := value.([]byte)
		if !ok {
			return reply, fmt.Errorf("unexpected %T", value)
		}
		if err = json.Unmarshal(data, &reply); err == nil && reply.Error != "" {
			err = fmt.Errorf("actor save: %s", reply.Error)
		}
		return reply, err
	}
	for shard := range report.Shards {
		shared[shard] = make([]sharedModel, report.Records)
		for i, key := range keys[shard] {
			value := bytes.Repeat([]byte{'0'}, report.ValueBytes)
			copy(value, fmt.Sprintf("initial/%d/%d/", shard, i))
			encoded, err := clusterstore.BusinessKey("sharding-mix", key)
			require.NoError(t, err)
			report.PrefillBytes[shard] += len(encoded) + len(value)
			require.LessOrEqual(t, report.PrefillBytes[shard], report.StoragePolicy.Bytes)
			revision, err := store.Create(context.Background(), key, value)
			require.NoError(t, err)
			shared[shard][i] = sharedModel{value: value, revision: revision}
		}
		reply, err := actorRequest(shard, "write:initial")
		require.NoError(t, err)
		states[shard] = (acceptanceLoadState{}).next("initial")
		require.Equal(t, states[shard], reply.State)
	}
	sample := func(phase string) {
		var memory runtime.MemStats
		runtime.ReadMemStats(&memory)
		resource := shardingMixResource{Phase: phase, HeapAlloc: memory.HeapAlloc, HeapObjects: memory.HeapObjects, Goroutines: runtime.NumGoroutine()}
		for _, directory := range directories {
			require.NoError(t, filepath.WalkDir(directory, func(path string, entry os.DirEntry, err error) error {
				if err != nil {
					return err
				}
				if entry.IsDir() {
					return nil
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if strings.HasSuffix(path, ".wal") {
					resource.WALBytes += info.Size()
				} else {
					resource.DiskOtherBytes += info.Size()
				}
				return nil
			}))
		}
		report.Resources = append(report.Resources, resource)
	}
	reconcileShared := func(shard int) error {
		for i := range shared[shard] {
			m := &shared[shard][i]
			if m.pending == nil {
				continue
			}
			record, err := store.Get(context.Background(), keys[shard][i])
			if err != nil {
				return err
			}
			if !record.Exists || !bytes.Equal(record.Value, m.value) && !bytes.Equal(record.Value, m.pending) {
				return fmt.Errorf("invalid uncertain record")
			}
			m.value, m.revision, m.pending = record.Value, record.Revision, nil
		}
		return nil
	}
	reconcileActor := func(shard int) error {
		if next := pendingStates[shard]; next != nil {
			reply, err := actorRequest(shard, "read")
			if err != nil {
				return err
			}
			if reply.State != states[shard] && reply.State != *next {
				return fmt.Errorf("invalid uncertain actor state")
			}
			states[shard], pendingStates[shard] = reply.State, nil
		}
		return nil
	}
	reconcile := func(shard int) error {
		if err := reconcileShared(shard); err != nil {
			return err
		}
		return reconcileActor(shard)
	}
	runPhase := func(name string, unavailable int, maintenance func() error) {
		phase := shardingMixPhase{Name: name, Shards: make([]shardingMixShard, report.Shards)}
		start := time.Now()
		var group sync.WaitGroup
		failures := make(chan error, report.Shards*3+1)
		for shard := range report.Shards {
			phase.Shards[shard] = shardingMixShard{ID: shard, Series: make(map[string]*storageMixSeries)}
			count := report.Operations
			if shard == unavailable {
				count = 1
			}
			for _, kind := range []string{"shared_store_write", "actor_state_save", "ownership_check"} {
				series := &storageMixSeries{}
				phase.Shards[shard].Series[kind] = series
				group.Go(func() {
					for op := range count {
						began := time.Now()
						var err error
						switch kind {
						case "shared_store_write":
							i := op % report.Records
							m := &shared[shard][i]
							value := bytes.Repeat([]byte{'1'}, report.ValueBytes)
							copy(value, fmt.Sprintf("%s/%d/%d/", name, shard, op))
							ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
							revision, e := store.CompareAndSwap(ctx, keys[shard][i], m.revision, value)
							cancel()
							err = e
							if err == nil {
								m.value, m.revision = value, revision
							} else {
								m.pending = value
							}
						case "actor_state_save":
							id := fmt.Sprintf("%s/%d/%d", name, shard, op)
							next := states[shard].next(id)
							reply, e := actorRequest(shard, "write:"+id)
							err = e
							if err == nil {
								if reply.State != next {
									failures <- fmt.Errorf("%s shard%d invalid actor state", name, shard)
									return
								}
								states[shard] = next
							} else {
								pendingStates[shard] = &next
							}
						case "ownership_check":
							ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
							client := caller.virtualShards[shard].cluster.client
							ownership, exists, e := client.lookup(ctx, virtualKey{"worker", names[shard]})
							err = e
							if err == nil && !exists {
								err = fmt.Errorf("missing ownership")
							}
							if err == nil {
								err = client.validate(ctx, ownership)
							}
							cancel()
						}
						series.Samples = append(series.Samples, time.Since(began).Nanoseconds())
						if err == nil {
							series.Confirmed++
						} else if kind == "ownership_check" {
							series.Failed++
						} else {
							series.writeFailure(err)
						}
						if shard == unavailable {
							if err == nil {
								failures <- fmt.Errorf("unavailable shard%d accepted %s", shard, kind)
							}
							continue
						}
						if err != nil && kind != "ownership_check" {
							check := reconcileShared
							if kind == "actor_state_save" {
								check = reconcileActor
							}
							if e := check(shard); e != nil {
								failures <- fmt.Errorf("%s/%s: %w", name, kind, e)
								return
							}
							series.ReadChecks++
						}
					}
				})
			}
		}
		if maintenance != nil {
			group.Go(func() { failures <- maintenance() })
		}
		group.Wait()
		close(failures)
		for err := range failures {
			require.NoError(t, err)
		}
		phase.Seconds = time.Since(start).Seconds()
		for shard, progress := range phase.Shards {
			for kind, series := range progress.Series {
				expected := report.Operations
				if shard == unavailable {
					expected = 1
				}
				require.Len(t, series.Samples, expected)
				require.Equal(t, expected, series.Confirmed+series.Unknown+series.Failed)
				if shard != unavailable {
					require.Positive(t, series.Confirmed, "%s shard%d %s actual progress", name, shard, kind)
				}
			}
		}
		report.Phases = append(report.Phases, phase)
		sample(name)
	}
	sample("prefilled")
	runPhase("baseline", -1, nil)
	observe("baseline", -1)
	// 独立副本集合只停止片零的多数派，其他片必须实际完成三类业务。
	stopped := declaration.Shards[0].Voters[:report.Replicas/2+1]
	for _, id := range stopped {
		require.NoError(t, n.systems[id].Stop(5*time.Second))
		stoppedNodes[id] = true
	}
	runPhase("shard_unavailable", 0, nil)
	observe("shard_unavailable", 0)
	recovery := time.Now()
	for _, id := range stopped {
		startReplica(id, false)
		stoppedNodes[id] = false
		report.Restarts++
	}
	waitShard(0)
	require.Eventually(t, func() bool { return reconcile(0) == nil }, 12*time.Second, 20*time.Millisecond)
	report.Recoveries = append(report.Recoveries, shardingMixRecovery{Name: "quorum_restore", Scope: "replica_start_to_consistent_read_and_pending_reconciliation", Shard: 0, Seconds: time.Since(recovery).Seconds(), Replicas: len(stopped)})
	runPhase("shard_recovered", -1, nil)
	observe("shard_recovered", -1)
	runPhase("compaction", -1, func() error {
		for shard, placement := range declaration.Shards {
			for _, id := range placement.Voters {
				ref, err := NewRef(members[id], coordinationShardPath(uint32(shard)))
				if err != nil {
					return err
				}
				result, err := n.systems[id].Ask(ref, clusterstore.RaftRuntimeCompact{}, 15*time.Second).Result()
				if err != nil {
					return err
				}
				if err = result.(clusterstore.RaftRuntimeResult).Err; err != nil {
					return err
				}
				report.Compactions++
			}
		}
		return nil
	})
	for _, id := range declaration.Shards[0].Voters {
		require.NoError(t, n.systems[id].Stop(5*time.Second))
	}
	recovery = time.Now()
	for _, id := range declaration.Shards[0].Voters {
		startReplica(id, false)
		report.Restarts++
	}
	waitShard(0)
	report.Recoveries = append(report.Recoveries, shardingMixRecovery{Name: "snapshot_wal_restore", Scope: "replica_start_to_consistent_read", Shard: 0, Seconds: time.Since(recovery).Seconds(), Replicas: report.Replicas})
	runPhase("wal_restarted", -1, nil)
	observe("wal_restarted", -1)
	for shard := range report.Shards {
		for i, m := range shared[shard] {
			record, err := store.Get(context.Background(), keys[shard][i])
			require.NoError(t, err)
			require.True(t, record.Exists)
			require.Equal(t, m.value, record.Value)
			require.Equal(t, m.revision, record.Revision)
			report.AuditedRecords++
		}
		reply, err := actorRequest(shard, "read")
		require.NoError(t, err)
		require.Equal(t, states[shard], reply.State)
		report.AuditedActors++
	}
}
