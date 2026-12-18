package observability

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestFindActorsPagesInstancesWithoutMailboxAccess(t *testing.T) {
	o, err := New(Options{Mode: Diagnostics})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, o.Close(context.Background())) })
	for i := 0; i < 700; i++ {
		o.UpdateActor(ActorSnapshot{InstanceID: fmt.Sprintf("a-%04d", i), Path: "/same", Lifecycle: "running"})
	}
	var after string
	seen := make(map[string]bool)
	for {
		page := o.FindActors(ActorQuery{After: after, Limit: 100})
		require.Equal(t, Available, page.Availability)
		require.LessOrEqual(t, len(page.Actors), 100)
		require.LessOrEqual(t, page.Scanned, 4096)
		for _, row := range page.Actors {
			require.Greater(t, row.Actor.InstanceID, after)
			require.False(t, seen[row.Actor.InstanceID])
			require.Equal(t, Available, row.Availability)
			seen[row.Actor.InstanceID] = true
		}
		after = page.NextCursor
		if !page.Truncated {
			break
		}
	}
	require.Len(t, seen, 700)
	page := o.FindActors(ActorQuery{Limit: 1000})
	require.Len(t, page.Actors, 256)
	require.True(t, page.Truncated)
	o.UpdateActor(ActorSnapshot{InstanceID: "z-last", Path: "/same", Lifecycle: "running"})
	page = o.FindActors(ActorQuery{After: after})
	require.Len(t, page.Actors, 1)
	require.Equal(t, "z-last", page.Actors[0].Actor.InstanceID)
}

func TestFindActorsDistinguishesStaleAndDisabled(t *testing.T) {
	o, err := New(Options{Mode: Diagnostics, TTL: time.Second})
	require.NoError(t, err)
	old := time.Now().Add(-2 * time.Second)
	o.UpdateActor(ActorSnapshot{InstanceID: "running", Lifecycle: "running", UpdatedAt: old})
	o.UpdateActor(ActorSnapshot{InstanceID: "stopped", Lifecycle: "stopped", UpdatedAt: old})
	page := o.FindActors(ActorQuery{})
	require.Len(t, page.Actors, 1)
	require.Equal(t, Stale, page.Actors[0].Availability)
	require.Equal(t, Unsupported, o.FindActors(ActorQuery{After: strings.Repeat("x", MaxIdentityBytes+1)}).Availability)
	require.NoError(t, o.Close(context.Background()))
	require.Equal(t, Closed, o.FindActors(ActorQuery{}).Availability)
	var absent *Observer
	require.Equal(t, Disabled, absent.FindActors(ActorQuery{}).Availability)
}

func TestFindActorsCursorMatchesAcceptedIdentityBytes(t *testing.T) {
	o, err := New(Options{Mode: Diagnostics})
	require.NoError(t, err)
	o.UpdateActor(ActorSnapshot{InstanceID: "\xff", Lifecycle: "running"})
	page := o.FindActors(ActorQuery{Limit: 1})
	require.Len(t, page.Actors, 1)
	require.Equal(t, "\xff", page.NextCursor)
	last := o.FindActors(ActorQuery{After: page.NextCursor})
	require.Equal(t, Available, last.Availability)
	require.Empty(t, last.Actors)
	require.NoError(t, o.Close(context.Background()))
}
