package actor

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/kercylan98/vivid/pkg/observability"
)

type clusterStore struct {
	cluster   *cluster
	namespace string
}

var _ vivid.ClusterStore = (*clusterStore)(nil)

func (c *cluster) Store(namespace string) vivid.ClusterStore {
	return &clusterStore{cluster: c, namespace: namespace}
}

// initializeStore 固定业务存储客户端，不依赖虚拟 Actor 的路由或托管会话。
func (c *cluster) initializeStore() error {
	o := c.system.options.ClusterOptions
	if o == nil || len(o.CoordinationMembers) == 0 {
		return nil
	}
	if err := o.Validate(); err != nil {
		return err
	}
	count := 1
	if o.Sharding != nil {
		count = len(o.Sharding.Shards)
	}
	c.stores = make([]*raftControlClient, count)
	c.storeLimits = make([]chan struct{}, count)
	for shard := range count {
		config := coordinationInitialConfig(o, 0)
		path := "/" + coordinationActorName
		if o.Sharding != nil {
			config = coordinationShardConfig(o, uint32(shard), 0)
			path = coordinationShardPath(uint32(shard))
		}
		config.NodeID = config.Voters[0]
		routes := make(map[uint64]vivid.ActorRef, len(config.Voters)+len(config.Learners))
		for _, id := range append(append([]uint64(nil), config.Voters...), config.Learners...) {
			ref, err := NewRef(o.CoordinationMembers[id], path)
			if err != nil {
				return err
			}
			routes[id] = ref
		}
		client, err := newRaftControlClient(c.system, config, routes)
		if err != nil {
			return err
		}
		for _, coordinator := range c.system.virtualCoordinators() {
			if coordinator != nil && coordinator.cluster != nil && coordinator.cluster.client.control.group == client.group {
				client = coordinator.cluster.client.control
				break
			}
		}
		c.stores[shard] = client
		c.storeLimits[shard] = make(chan struct{}, 64)
	}
	c.storeControl, c.storeSlots = c.stores[0], c.storeLimits[0]
	return nil
}

func (s *clusterStore) control(key string) (*raftControlClient, chan struct{}) {
	c := s.cluster
	if len(c.stores) == 0 {
		return c.storeControl, c.storeSlots
	}
	index := logicalShard(len(c.stores), "store", s.namespace, key)
	return c.stores[index], c.storeLimits[index]
}

func (s *clusterStore) begin(ctx context.Context, slots chan struct{}) (context.Context, func(), error) {
	if ctx == nil {
		return nil, nil, vivid.ErrorIllegalArgument
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	c := s.cluster
	c.system.statusLock.Lock()
	status := c.system.status
	c.system.statusLock.Unlock()
	switch status {
	case ready, starting:
		return nil, nil, vivid.ErrorActorSystemNotStarted
	case stopping, stop:
		return nil, nil, vivid.ErrorActorSystemStopped
	}
	if slots == nil {
		return nil, nil, vivid.ErrorClusterStoreNotEnabled
	}
	select {
	case slots <- struct{}{}:
	default:
		return nil, nil, vivid.ErrorClusterStoreOverloaded
	}
	var cancel context.CancelFunc
	if _, ok := ctx.Deadline(); ok {
		ctx, cancel = context.WithCancel(ctx)
	} else {
		ctx, cancel = context.WithTimeout(ctx, 5*time.Second)
	}
	stop := context.AfterFunc(c.system.options.Context, cancel)
	return ctx, func() { stop(); cancel(); <-slots }, nil
}

func (s *clusterStore) Get(ctx context.Context, key string) (_ vivid.ClusterStoreRecord, resultErr error) {
	ctx, trace, started := beginStoreObservation(s.cluster.system.observer, ctx)
	if !started.IsZero() {
		defer func() {
			recordStoreObservation(s.cluster.system.observer, trace, started, observability.KindStore, observability.PhaseComplete, "store.get", resultErr)
		}()
	}
	encoded, err := clusterstore.BusinessKey(s.namespace, key)
	if err != nil {
		return vivid.ClusterStoreRecord{}, vivid.ErrorIllegalArgument.With(err)
	}
	control, slots := s.control(key)
	ctx, done, err := s.begin(ctx, slots)
	if err != nil {
		return vivid.ClusterStoreRecord{}, err
	}
	defer done()
	response, err := control.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, encoded)
	if err != nil {
		return vivid.ClusterStoreRecord{}, publicClusterStoreError(err)
	}
	record := response.Record()
	if record.Err != nil {
		return vivid.ClusterStoreRecord{}, publicClusterStoreError(record.Err)
	}
	revision := vivid.ClusterStoreRevision{}
	if record.Exists {
		revision = vivid.ClusterStoreRevision{Group: control.group, Index: record.Revision}
	}
	return vivid.ClusterStoreRecord{Value: record.Value, Revision: revision, Exists: record.Exists}, nil
}

func (s *clusterStore) Create(ctx context.Context, key string, value []byte) (vivid.ClusterStoreRevision, error) {
	return s.write(ctx, key, vivid.ClusterStoreRevision{}, value, false)
}

func (s *clusterStore) CompareAndSwap(ctx context.Context, key string, revision vivid.ClusterStoreRevision, value []byte) (vivid.ClusterStoreRevision, error) {
	if revision.Index == 0 || revision.Group == [32]byte{} {
		return vivid.ClusterStoreRevision{}, vivid.ErrorIllegalArgument
	}
	return s.write(ctx, key, revision, value, false)
}

func (s *clusterStore) Delete(ctx context.Context, key string, revision vivid.ClusterStoreRevision) error {
	if revision.Index == 0 || revision.Group == [32]byte{} {
		return vivid.ErrorIllegalArgument
	}
	_, err := s.write(ctx, key, revision, nil, true)
	return err
}

func (s *clusterStore) write(ctx context.Context, key string, revision vivid.ClusterStoreRevision, value []byte, remove bool) (_ vivid.ClusterStoreRevision, resultErr error) {
	ctx, trace, started := beginStoreObservation(s.cluster.system.observer, ctx)
	if !started.IsZero() {
		defer func() {
			recordStoreObservation(s.cluster.system.observer, trace, started, observability.KindStore, observability.PhaseComplete, "store.write", resultErr)
		}()
	}
	encoded, err := clusterstore.BusinessKey(s.namespace, key)
	if err != nil || len(value) > 1<<20 {
		return vivid.ClusterStoreRevision{}, vivid.ErrorIllegalArgument.With(err)
	}
	control, slots := s.control(key)
	ctx, done, err := s.begin(ctx, slots)
	if err != nil {
		return vivid.ClusterStoreRevision{}, err
	}
	defer done()
	if revision.Index != 0 && revision.Group != control.group {
		return vivid.ClusterStoreRevision{}, vivid.ErrorClusterStoreConflict
	}
	operation := clusterstore.BusinessPut
	if len(value) > control.initial.Storage.Effective().ValueBytes {
		return vivid.ClusterStoreRevision{}, vivid.ErrorClusterStoreCapacity
	}
	if remove {
		operation = clusterstore.BusinessDelete
	}
	// 本地 Ask 和编码可能晚于调用方返回，超时后仍不得引用用户可修改的输入。
	command := clusterstore.Command{Operation: operation, Key: encoded, ExpectedRevision: revision.Index, Value: bytes.Clone(value)}
	response, err := control.call(ctx, clusterstore.RaftControlExecute, command, "")
	if err != nil {
		return vivid.ClusterStoreRevision{}, publicClusterStoreError(err)
	}
	execution := response.Execution()
	if err = errors.Join(execution.Err, execution.Result.Err); err != nil {
		return vivid.ClusterStoreRevision{}, publicClusterStoreError(err)
	}
	if !execution.Result.Applied {
		return vivid.ClusterStoreRevision{}, vivid.ErrorClusterStoreConflict
	}
	return vivid.ClusterStoreRevision{Group: control.group, Index: execution.Result.Revision}, nil
}

func publicClusterStoreError(err error) error {
	switch {
	case errors.Is(err, clusterstore.ErrRaftOutcomeUnknown):
		return vivid.ErrorClusterStoreOutcomeUnknown.With(err)
	case errors.Is(err, clusterstore.ErrCapacity):
		return vivid.ErrorClusterStoreCapacity.With(err)
	case errors.Is(err, clusterstore.ErrRaftReadCapacity), errors.Is(err, clusterstore.ErrRaftExecutionCapacity), errors.Is(err, clusterstore.ErrRaftCapacity):
		return vivid.ErrorClusterStoreOverloaded.With(err)
	case errors.Is(err, vivid.ErrorActorSystemStopped):
		return err
	default:
		return vivid.ErrorClusterStoreUnavailable.With(err)
	}
}
