package actor_test

import (
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/future"
	"github.com/kercylan98/vivid/pkg/clusteradmin"
)

func clusterReady(system vivid.ActorSystem, timeout ...time.Duration) vivid.Future[vivid.ClusterJoinResult] {
	admin, err := clusteradmin.New(system)
	if err != nil {
		return future.NewFutureFail[vivid.ClusterJoinResult](err)
	}
	return admin.Ready(timeout...)
}

func clusterSnapshot(system vivid.ActorSystem, timeout ...time.Duration) vivid.Future[vivid.ClusterSnapshot] {
	admin, err := clusteradmin.New(system)
	if err != nil {
		return future.NewFutureFail[vivid.ClusterSnapshot](err)
	}
	return admin.Snapshot(timeout...)
}
