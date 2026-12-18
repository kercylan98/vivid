package serialization

import (
	"bytes"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriterDeterministicMap_ConcurrentScratchIsolation(t *testing.T) {
	const workers = 16
	inputs := make([]map[string]uint64, workers)
	expected := make([][]byte, workers)
	for worker := range workers {
		inputs[worker] = make(map[string]uint64, 16)
		for i := range 16 {
			inputs[worker][fmt.Sprintf("tenant-%02d-%02d", worker, i)] = uint64(worker*100 + i)
		}
		writer := NewWriter(WriterOptions{Deterministic: true})
		writer.Write(inputs[worker])
		require.NoError(t, writer.Err())
		expected[worker] = bytes.Clone(writer.Bytes())
	}
	failures := make(chan error, workers)
	var group sync.WaitGroup
	for worker := range workers {
		group.Go(func() {
			for range 64 {
				writer := GetWriter(WriterOptions{Deterministic: true, Limits: EncodeLimits{MaxDepth: 8, MaxElements: 32, MaxBytes: 4096}})
				writer.Write(inputs[worker])
				err := writer.Err()
				equal := bytes.Equal(expected[worker], writer.Bytes())
				PutWriter(writer)
				if err != nil {
					failures <- err
					return
				}
				if !equal {
					failures <- fmt.Errorf("worker %d received another map's scratch data", worker)
					return
				}
			}
		})
	}
	group.Wait()
	close(failures)
	for err := range failures {
		require.NoError(t, err)
	}
}
