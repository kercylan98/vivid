package actor

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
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
	c.storeSlots = make(chan struct{}, 64)
	if v := c.system.virtualCoordinator.cluster; v != nil {
		c.storeControl = v.client.control
		return nil
	}
	config := coordinationInitialConfig(o, 0)
	config.NodeID = config.Voters[0]
	routes := make(map[uint64]vivid.ActorRef, len(o.CoordinationMembers))
	for id, address := range o.CoordinationMembers {
		ref, err := NewRef(address, "/"+coordinationActorName)
		if err != nil {
			return err
		}
		routes[id] = ref
	}
	var err error
	c.storeControl, err = newRaftControlClient(c.system, config, routes)
	return err
}

func (s *clusterStore) begin(ctx context.Context) (context.Context, func(), error) {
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
	if c.storeControl == nil {
		return nil, nil, vivid.ErrorClusterStoreNotEnabled
	}
	select {
	case c.storeSlots <- struct{}{}:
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
	return ctx, func() { stop(); cancel(); <-c.storeSlots }, nil
}

func (s *clusterStore) Get(ctx context.Context, key string) (vivid.ClusterStoreRecord, error) {
	encoded, err := clusterstore.BusinessKey(s.namespace, key)
	if err != nil {
		return vivid.ClusterStoreRecord{}, vivid.ErrorIllegalArgument.With(err)
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return vivid.ClusterStoreRecord{}, err
	}
	defer done()
	response, err := s.cluster.storeControl.call(ctx, clusterstore.RaftControlGet, clusterstore.Command{}, encoded)
	if err != nil {
		return vivid.ClusterStoreRecord{}, publicClusterStoreError(err)
	}
	record := response.Record()
	if record.Err != nil {
		return vivid.ClusterStoreRecord{}, publicClusterStoreError(record.Err)
	}
	return vivid.ClusterStoreRecord{Value: record.Value, Revision: record.Revision, Exists: record.Exists}, nil
}

func (s *clusterStore) Create(ctx context.Context, key string, value []byte) (uint64, error) {
	return s.write(ctx, key, 0, value, false)
}

func (s *clusterStore) CompareAndSwap(ctx context.Context, key string, revision uint64, value []byte) (uint64, error) {
	if revision == 0 {
		return 0, vivid.ErrorIllegalArgument
	}
	return s.write(ctx, key, revision, value, false)
}

func (s *clusterStore) Delete(ctx context.Context, key string, revision uint64) error {
	if revision == 0 {
		return vivid.ErrorIllegalArgument
	}
	_, err := s.write(ctx, key, revision, nil, true)
	return err
}

func (s *clusterStore) write(ctx context.Context, key string, revision uint64, value []byte, remove bool) (uint64, error) {
	encoded, err := clusterstore.BusinessKey(s.namespace, key)
	if err != nil || len(value) > 1<<20 {
		return 0, vivid.ErrorIllegalArgument.With(err)
	}
	ctx, done, err := s.begin(ctx)
	if err != nil {
		return 0, err
	}
	defer done()
	operation := clusterstore.BusinessPut
	if len(value) > s.cluster.storeControl.initial.Storage.Effective().ValueBytes {
		return 0, vivid.ErrorClusterStoreCapacity
	}
	if remove {
		operation = clusterstore.BusinessDelete
	}
	// 本地 Ask 和编码可能晚于调用方返回，超时后仍不得引用用户可修改的输入。
	command := clusterstore.Command{Operation: operation, Key: encoded, ExpectedRevision: revision, Value: bytes.Clone(value)}
	response, err := s.cluster.storeControl.call(ctx, clusterstore.RaftControlExecute, command, "")
	if err != nil {
		return 0, publicClusterStoreError(err)
	}
	execution := response.Execution()
	if err = errors.Join(execution.Err, execution.Result.Err); err != nil {
		return 0, publicClusterStoreError(err)
	}
	if !execution.Result.Applied {
		return 0, vivid.ErrorClusterStoreConflict
	}
	return execution.Result.Revision, nil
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
