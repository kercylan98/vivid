package vivid

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClusterStorage_DefaultsAndValidation(t *testing.T) {
	var zero ClusterStorageOptions
	require.Equal(t, ClusterStorageOptions{Bytes: 16 << 20, Entries: 32768, ValueBytes: 1 << 20, ActorStateBytes: 64 << 10}, zero.Effective())
	require.Equal(t, ClusterStorageOptions{}, zero, "补齐不修改调用方")
	for _, bad := range []ClusterStorageOptions{{Bytes: -1}, {Bytes: (128 << 20) + 1}, {Entries: -1}, {Entries: (1 << 20) + 1}, {ValueBytes: -1}, {ValueBytes: (1 << 20) + 1}, {ActorStateBytes: -1}, {ActorStateBytes: (1 << 20) - 23}} {
		require.ErrorIs(t, bad.Validate(), ErrorIllegalArgument)
	}
	options := NewActorSystemClusterOptions(WithActorSystemClusterStorage(ClusterStorageOptions{Bytes: 32 << 20, ActorStateBytes: 128 << 10}))
	require.Equal(t, 32768, options.Storage.Entries)
	require.Equal(t, 128<<10, options.Storage.ActorStateBytes)
	require.NoError(t, options.Storage.Validate())
}
