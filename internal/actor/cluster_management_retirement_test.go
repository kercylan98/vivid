package actor

import (
	"context"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/stretchr/testify/require"
)

func TestRetirement_ObservesDrainWithoutChangingAdmission(t *testing.T) {
	killed, release := make(chan struct{}), make(chan struct{})
	system := newVirtualTestSystem(t, vivid.VirtualActorProviderFN(func(string, string) vivid.Actor {
		return vivid.ActorFN(func(ctx vivid.ActorContext) {
			switch ctx.Message().(type) {
			case int:
				ctx.Reply(1)
			case *vivid.OnKilled:
				close(killed)
				<-release
			}
		})
	}), vivid.VirtualActorOptions{})
	management, err := NewClusterManagement(system.System)
	require.NoError(t, err)
	identity := system.Cluster().VirtualRef("worker", "one")
	require.NoError(t, system.Ask(identity, 1).Wait())
	report, err := management.Retirement(context.Background())
	require.NoError(t, err)
	require.False(t, report.ReadyToStop)
	require.False(t, report.VirtualActors.Draining)
	require.Positive(t, report.VirtualActors.Entries)
	go func() { _ = management.DrainVirtualActors(0) }()
	<-killed
	report, err = management.Retirement(context.Background())
	require.NoError(t, err)
	require.True(t, report.VirtualActors.Draining)
	require.False(t, report.VirtualActors.Finished)
	require.False(t, report.ReadyToStop)
	close(release)
	require.NoError(t, management.DrainVirtualActors(time.Second))
	report, err = management.Retirement(context.Background())
	require.NoError(t, err)
	require.True(t, report.ReadyToStop)
	require.Zero(t, report.VirtualActors.Entries)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = management.Retirement(ctx)
	require.ErrorIs(t, err, context.Canceled)
}
