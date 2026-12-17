package vivid

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestClusterStoreRevision_TextAndJSON(t *testing.T) {
	revision := ClusterStoreRevision{Group: [32]byte{7}, Index: 19}
	data, err := json.Marshal(revision)
	require.NoError(t, err)
	var decoded ClusterStoreRevision
	require.NoError(t, json.Unmarshal(data, &decoded))
	require.Equal(t, revision, decoded)
	require.NoError(t, decoded.UnmarshalText(nil))
	require.Equal(t, ClusterStoreRevision{}, decoded)
	for _, invalid := range []string{"19", ":1", revision.String() + ":1", revision.String()[:64] + ":019", revision.String()[:64] + ":0"} {
		require.Error(t, decoded.UnmarshalText([]byte(invalid)))
		require.Equal(t, ClusterStoreRevision{}, decoded, "失败不修改原版本")
	}
}
