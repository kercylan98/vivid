package serialization

import (
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriterDeterministicMap_PureSnapshotClearsReferences(t *testing.T) {
	plan := loadMapEncodePlan(reflect.TypeFor[map[string]*int]())
	require.True(t, plan.reusable)
	buffer := plan.borrowPairs(2)
	value := 42
	buffer.pairs.Index(0).Field(0).SetString("retained identity")
	buffer.pairs.Index(0).Field(1).Set(reflect.ValueOf(&value))
	plan.releasePairs(buffer)
	for i := range buffer.pairs.Len() {
		require.True(t, buffer.pairs.Index(i).IsZero(), "归还的纯值快照不得保留业务引用")
	}
	custom := loadMapEncodePlan(reflect.TypeFor[map[clearingMapKey]string]())
	require.False(t, custom.reusable, "可被自定义 Codec 保存的实例不能被池化覆盖")
}
