package clusterstore

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// BenchmarkRaftSnapshotExport 测量快照元数据与完整读取，不包含网络或安装。
func BenchmarkRaftSnapshotExport(b *testing.B) {
	for _, kind := range []string{"fixed", "joint"} {
		b.Run(kind, func(b *testing.B) {
			initial, first, _ := raftConfigurationSequence(b)
			storage, err := CreateRaftStorage(filepath.Join(b.TempDir(), "export.wal"), initial)
			require.NoError(b, err)
			defer storage.Close()
			entries := []RaftEntry{{Index: 1, Term: 1}, {Index: 2, Term: 1}}
			if kind == "joint" {
				entries[1].Type, entries[1].Data = RaftEntryConfiguration, first
			}
			require.NoError(b, storage.Save(RaftUpdate{HardState: RaftHardState{Term: 1, Commit: 2}, Entries: entries}))
			var store Store
			_, err = store.Apply(1, Command{Operation: Put, Key: "snapshot", Value: make([]byte, 64<<10)})
			require.NoError(b, err)
			_, err = store.Apply(2, Command{})
			require.NoError(b, err)
			require.NoError(b, storage.Compact(store.Snapshot()))
			b.Run("metadata", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := storage.SnapshotMetadata(); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run("snapshot", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					if _, err := storage.Snapshot(); err != nil {
						b.Fatal(err)
					}
				}
			})
		})
	}
}
