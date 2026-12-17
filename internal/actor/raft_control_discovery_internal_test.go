package actor

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/clusterstore"
	"github.com/stretchr/testify/require"
)

func TestRaftControlDiscovery_ContactSnapshots(t *testing.T) {
	address := admissionSystemAddress(t)
	o := coordinationTestOptions(filepath.Join(t.TempDir(), "source.wal"), address)
	source := coordinationTestSystem(t, o)
	require.NoError(t, source.Start())
	waitCoordinationLeader(t, source)
	prepare, err := source.prepareCoordinationLearner(clusterstore.CoordinationLearnerRequest{ID: 4, Address: admissionSystemAddress(t)}).Result()
	require.NoError(t, err)
	caller := publicVirtualSystem(t, admissionSystemAddress(t))
	config := coordinationInitialConfig(source.options.ClusterOptions, 1)
	client, err := newRaftControlClient(caller, config, map[uint64]vivid.ActorRef{1: source.coordinationRef})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	response, err := client.askRef(ctx, source.coordinationRef, 0, &clusterstore.RaftControlRequest{Operation: clusterstore.RaftControlDiscover})
	require.NoError(t, err)
	members, err := clusterstore.RaftControlRegistration(config, response)
	require.NoError(t, err)
	old := client.contacts.Load()
	require.NoError(t, client.publishContacts(source.coordinationRef, response, members))
	current := client.contacts.Load()
	require.Nil(t, old.routes[4])
	require.Equal(t, prepare.Address, current.routes[4].GetAddress())
	// 旧版本不能回退已发布表；同版本增删或高版本改址也不能替换已有身份。
	stale := *response
	stale.Revision--
	require.NoError(t, client.publishContacts(source.coordinationRef, &stale, members[:1]))
	require.Same(t, current, client.contacts.Load())
	conflict := append([]clusterstore.RegisteredMember(nil), members...)
	conflict[1].Address = "conflict:9104"
	require.Error(t, client.publishContacts(source.coordinationRef, response, conflict))
	newer := *response
	newer.Revision++
	require.Error(t, client.publishContacts(source.coordinationRef, &newer, members[:1]))
	wrong, err := NewRef(admissionSystemAddress(t), source.coordinationRef.GetPath())
	require.NoError(t, err)
	require.Error(t, client.publishContacts(wrong, &newer, members))
	wrongPath, err := NewRef(source.coordinationRef.GetAddress(), "/@shard-0")
	require.NoError(t, err)
	require.Error(t, client.publishContacts(wrongPath, response, members))
	require.Same(t, current, client.contacts.Load())
	// 多个调用同时刷新，旧不可变快照仍保持可读；终结后无后台刷新任务。
	var wg sync.WaitGroup
	errors := make(chan error, 16)
	for range 16 {
		wg.Add(1)
		go func() { defer wg.Done(); errors <- client.discoverContact(ctx, source.coordinationRef) }()
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	require.Equal(t, []uint64{1, 4}, client.contacts.Load().peers)
	require.Equal(t, []uint64{1}, old.peers)
	cancelled, stop := context.WithCancel(context.Background())
	stop()
	require.ErrorIs(t, client.discoverContact(cancelled, source.coordinationRef), context.Canceled)
}
