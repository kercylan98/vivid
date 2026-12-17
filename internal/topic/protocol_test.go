package topic

import (
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestProtocolRoundTripAndBounds(t *testing.T) {
	input := &Publish{Cluster: "cluster", Instance: "instance", Topic: "orders", Data: []byte("encoded")}
	writer := serialization.NewWriter()
	require.NoError(t, input.Encode(writer, input))
	var decoded Publish
	require.NoError(t, decoded.Decode(serialization.NewReader(writer.Bytes()), &decoded))
	require.Equal(t, *input, decoded)
	input.Data[0] = 'X'
	require.Equal(t, "encoded", string(decoded.Data))
	for length := range len(writer.Bytes()) {
		var value Publish
		require.Error(t, value.Decode(serialization.NewReader(writer.Bytes()[:length]), &value))
	}
	for _, name := range []string{"", "bad topic", string([]byte{255})} {
		require.False(t, ValidName(name))
	}
	input.Data = make([]byte, MaxMessageBytes+1)
	require.ErrorIs(t, input.Encode(serialization.NewWriter(), input), ErrInvalid)
	var limited Publish
	require.ErrorIs(t, limited.Decode(serialization.NewReader(writer.Bytes(), serialization.DecodeLimits{MaxAllocationBytes: 1}), &limited), serialization.ErrDecodeLimit)
}
