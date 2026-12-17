package delivery

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/kercylan98/vivid"
	"github.com/kercylan98/vivid/internal/serialization"
	"github.com/stretchr/testify/require"
)

func testProducerOptions() vivid.DeliveryProducerOptions {
	return vivid.DeliveryProducerOptions{Capacity: 4, MaxBytes: 1024, RetryInterval: 10 * time.Millisecond}
}
func offlineRPC(ctx context.Context, _ *Request) (*Response, error) {
	return nil, errors.New("offline")
}
func bytesEncoder(m vivid.Message) ([]byte, error) { return append([]byte(nil), m.([]byte)...), nil }
func TestDeliveryProtocol_RoundTripAndBounds(t *testing.T) {
	requests := []*Request{{Op: Open, Consumer: "orders", Producer: "p", Sequence: 1}, {Op: Push, Consumer: "orders", Producer: "p", Session: "s", Sequence: 1, Data: []byte{1, 2, 3}}, {Op: Poll, Consumer: "orders", Producer: "p", Session: "s", Sequence: 2}}
	for _, v := range requests {
		w := serialization.NewWriter()
		require.NoError(t, v.Encode(w, v))
		var decoded Request
		require.NoError(t, decoded.Decode(serialization.NewReader(w.Bytes()), &decoded))
		require.Equal(t, v, &decoded)
		decoded.Data = append(decoded.Data, 7)
		require.NotEqual(t, v.Data, decoded.Data)
		for n := 0; n < len(w.Bytes()); n++ {
			var d Request
			require.Error(t, d.Decode(serialization.NewReader(w.Bytes()[:n]), &d))
		}
	}
	for _, v := range []*Request{nil, {}, {Op: Open, Consumer: "bad name", Producer: "p", Sequence: 1}, {Op: Push, Consumer: "orders", Producer: "p", Session: "s", Sequence: 1, Data: make([]byte, MaxMessageBytes+1)}, {Op: Poll, Consumer: "orders", Producer: "p", Session: "s", Sequence: ^uint64(0)}} {
		require.False(t, v.Valid())
	}
	v := &Response{Code: Confirmed, Consumer: "orders", Producer: "p", Session: "s", Sequence: 7, Confirmed: 7, Credit: 23}
	w := serialization.NewWriter()
	require.NoError(t, v.Encode(w, v))
	var d Response
	require.NoError(t, d.Decode(serialization.NewReader(w.Bytes()), &d))
	require.Equal(t, v, &d)
}
func TestOutbox_RecoveryLockAndCorruption(t *testing.T) {
	path := filepath.Join(t.TempDir(), "orders.outbox")
	b, s, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	_, _, err = OpenOutbox(path, "local", "orders")
	require.ErrorIs(t, err, ErrOutboxInUse)
	s.Confirmed = 40
	s.Entries = [][]byte{[]byte("one"), []byte("two")}
	require.NoError(t, b.Save(s))
	require.NoError(t, b.Close())
	b, fresh, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.Equal(t, s, fresh)
	require.NoError(t, b.Close())
	original, err := os.ReadFile(path)
	require.NoError(t, err)
	_, _, err = OpenOutbox(path, "other", "orders")
	require.Error(t, err)
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
	for i := 0; i < len(original); i++ {
		_, err := decodeSnapshot(original[:i])
		require.Error(t, err)
	}
	original[len(original)/2] ^= 1
	require.NoError(t, os.WriteFile(path, original, 0600))
	_, _, err = OpenOutbox(path, "local", "orders")
	require.ErrorIs(t, err, ErrOutboxCorrupt)
	// 失败必须释放锁并保留原坏文件。
	_, _, err = OpenOutbox(path, "local", "orders")
	require.ErrorIs(t, err, ErrOutboxCorrupt)
	after, err = os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, original, after)
}
func TestOutbox_ProcessCrash(t *testing.T) {
	if path := os.Getenv("VIVID_DELIVERY_CRASH_OUTBOX"); path != "" {
		options := testProducerOptions()
		options.OutboxPath = path
		p, err := NewProducer(context.Background(), "local", "orders", options, offlineRPC, bytesEncoder)
		if err != nil {
			os.Exit(41)
		}
		if _, err = p.Enqueue(context.Background(), []byte("durable-before-crash")); err != nil {
			os.Exit(42)
		}
		os.Exit(23) // 不执行 Close 或 defer，验证已接纳快照不依赖正常退出。
	}
	path := filepath.Join(t.TempDir(), "crash.outbox")
	exe, err := os.Executable()
	require.NoError(t, err)
	command := exec.Command(exe, "-test.run=^TestOutbox_ProcessCrash$")
	command.Env = append(os.Environ(), "VIVID_DELIVERY_CRASH_OUTBOX="+path)
	output, err := command.CombinedOutput()
	var exited *exec.ExitError
	require.ErrorAs(t, err, &exited, "%s", output)
	require.Equal(t, 23, exited.ExitCode())
	b, s, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("durable-before-crash")}, s.Entries)
	require.NoError(t, b.Close())
}
func TestDeliveryProducer_BoundedRecoveryAndCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "producer.outbox")
	o := testProducerOptions()
	o.OutboxPath = path
	o.Capacity = 1
	p, err := NewProducer(context.Background(), "local", "orders", o, offlineRPC, bytesEncoder)
	require.NoError(t, err)
	receipt, err := p.Enqueue(context.Background(), []byte("one"))
	require.NoError(t, err)
	_, err = p.Enqueue(context.Background(), []byte("two"))
	require.ErrorIs(t, err, vivid.ErrorDeliveryOverloaded)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, receipt.Wait(ctx), vivid.ErrorDeliveryOutcomeUnknown)
	require.Equal(t, 1, p.Stats().Pending)
	require.NoError(t, p.Close())
	require.ErrorIs(t, receipt.Wait(context.Background()), vivid.ErrorDeliveryOutcomeUnknown)
	p, err = NewProducer(context.Background(), "local", "orders", o, offlineRPC, bytesEncoder)
	require.NoError(t, err)
	require.Equal(t, receipt.ProducerID(), p.id)
	require.Equal(t, uint64(1), p.queue[0].receipt.sequence)
	require.Equal(t, []byte("one"), p.queue[0].data)
	require.NoError(t, p.Close())
	o.MaxBytes = 1
	p, err = NewProducer(context.Background(), "local", "orders", o, offlineRPC, bytesEncoder)
	require.ErrorIs(t, err, vivid.ErrorDeliveryOverloaded)
	require.Nil(t, p)
	b, _, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.NoError(t, b.Close())
}
func TestDeliveryProducer_StorageFailureStopsWithoutFalseConfirmation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "storage.outbox")
	o := testProducerOptions()
	o.OutboxPath = path
	p, err := NewProducer(context.Background(), "local", "orders", o, offlineRPC, bytesEncoder)
	require.NoError(t, err)
	r, err := p.Enqueue(context.Background(), []byte("pending"))
	require.NoError(t, err)
	p.mu.Lock()
	p.box.path = filepath.Join(t.TempDir(), "absent", "cannot-write")
	p.mu.Unlock()
	require.ErrorIs(t, p.acknowledge(1), vivid.ErrorDeliveryStorage)
	require.Equal(t, 1, p.Stats().Pending)
	_, err = p.Enqueue(context.Background(), []byte("more"))
	require.ErrorIs(t, err, vivid.ErrorDeliveryOutcomeUnknown)
	require.ErrorIs(t, p.Close(), vivid.ErrorDeliveryStorage)
	require.ErrorIs(t, r.Wait(context.Background()), vivid.ErrorDeliveryOutcomeUnknown)
	b, state, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.Equal(t, [][]byte{[]byte("pending")}, state.Entries)
	require.NoError(t, b.Close())
}

func TestOutbox_InterruptedTemporarySnapshotIsBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "interrupted.outbox")
	box, state, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	state.Entries = [][]byte{[]byte("committed")}
	require.NoError(t, box.Save(state))
	require.NoError(t, box.Close())
	require.NoError(t, os.WriteFile(path+".pending", []byte("incomplete next snapshot"), 0600))
	box, recovered, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.Equal(t, state, recovered)
	recovered.Entries = append(recovered.Entries, []byte("next"))
	require.NoError(t, box.Save(recovered))
	require.NoError(t, box.Close())
	_, err = os.Stat(path + ".pending")
	require.ErrorIs(t, err, os.ErrNotExist)
	box, latest, err := OpenOutbox(path, "local", "orders")
	require.NoError(t, err)
	require.Equal(t, recovered, latest)
	require.NoError(t, box.Close())
}
