package serialization

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

type clearingMapKey struct {
	ID     uint32
	Source *map[clearingMapKey]string
}

func (key *clearingMapKey) Encode(writer *Writer, message any) error {
	actual := message.(*clearingMapKey)
	clear(*actual.Source)
	return writer.Write(actual.ID).Err()
}

func (key *clearingMapKey) Decode(reader *Reader, message any) error {
	return reader.Read(&message.(*clearingMapKey).ID)
}

func TestWriterDeterministicMap_KeyCallbackCannotTruncateSnapshot(t *testing.T) {
	for _, n := range []int{1, 3, 64} {
		t.Run(strconv.Itoa(n), func(t *testing.T) {
			source := make(map[clearingMapKey]string, n)
			for i := range n {
				source[clearingMapKey{ID: uint32(i), Source: &source}] = strconv.Itoa(i)
			}
			writer := NewWriter(WriterOptions{Deterministic: true})
			writer.Write(source)
			require.NoError(t, writer.Err())
			require.Empty(t, source, "必须实际执行修改原 map 的键回调")
			var decoded map[clearingMapKey]string
			require.NoError(t, NewReader(writer.Bytes()).Read(&decoded))
			require.Len(t, decoded, n)
			for key, value := range decoded {
				require.Equal(t, strconv.Itoa(int(key.ID)), value)
			}
		})
	}
}
