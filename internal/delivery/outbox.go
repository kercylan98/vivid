package delivery

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"

	"github.com/google/uuid"
	"github.com/kercylan98/vivid/internal/topic"
)

var ErrOutboxInUse = errors.New("delivery outbox is already in use")
var ErrOutboxUnsupported = errors.New("delivery outbox locking is unsupported on this platform")
var ErrOutboxCorrupt = errors.New("delivery outbox is corrupt or has an unsupported format")

const outboxMagic = "VVDOUT01"
const maxOutboxSize = MaxBytes + MaxPending*4 + 2048

type Snapshot struct {
	ID, Address, Consumer string
	Confirmed             uint64
	Entries               [][]byte
}
type Outbox struct {
	path string
	lock *os.File
}

// OpenOutbox 先取得独立锁文件，损坏或绑定不符时只读拒绝，不截断修复。
func OpenOutbox(path, address, consumer string) (*Outbox, Snapshot, error) {
	var state Snapshot
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, state, err
	}
	if err = os.MkdirAll(filepath.Dir(absolute), 0700); err != nil {
		return nil, state, err
	}
	lock, err := os.OpenFile(absolute+".lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, state, err
	}
	if err = lockOutbox(lock); err != nil {
		lock.Close()
		return nil, state, err
	}
	box := &Outbox{absolute, lock}
	f, err := os.Open(absolute)
	if errors.Is(err, os.ErrNotExist) {
		state = Snapshot{ID: uuid.NewString(), Address: address, Consumer: consumer}
		if err = box.Save(state); err != nil {
			box.Close()
			return nil, state, err
		}
		return box, state, nil
	}
	if err != nil {
		box.Close()
		return nil, state, err
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxOutboxSize+1))
	closeErr := f.Close()
	if readErr != nil || closeErr != nil {
		box.Close()
		return nil, state, errors.Join(readErr, closeErr)
	}
	state, err = decodeSnapshot(data)
	if err == nil && (state.Address != address || state.Consumer != consumer) {
		err = fmt.Errorf("outbox target mismatch")
	}
	if err != nil {
		box.Close()
		return nil, Snapshot{}, err
	}
	return box, state, nil
}
func (b *Outbox) Close() error {
	if b == nil {
		return nil
	}
	return b.lock.Close()
}

// Save 同目录写完整快照，Sync 后原子替换并同步目录；同时最多保留两个有界快照。
// 替换后同步失败也视为未知持久化结果，调用方必须终止并从文件重新恢复。
func (b *Outbox) Save(s Snapshot) error {
	data, err := encodeSnapshot(s)
	if err != nil {
		return err
	}
	name := b.path + ".pending"
	if info, statErr := os.Lstat(name); statErr == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("outbox pending path is not a regular file")
		}
		if err = os.Remove(name); err != nil {
			return err
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return statErr
	}
	temp, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(name)
	if _, err = temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err = temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err = temp.Close(); err != nil {
		return err
	}
	return replaceOutbox(name, b.path)
}
func encodeSnapshot(s Snapshot) ([]byte, error) {
	if len(s.Entries) > MaxPending || s.Confirmed > ^uint64(0)-uint64(len(s.Entries))-2 {
		return nil, ErrOutboxCorrupt
	}
	var b bytes.Buffer
	b.WriteString(outboxMagic)
	for _, v := range []string{s.ID, s.Address, s.Consumer} {
		if len(v) < 1 || len(v) > 512 {
			return nil, ErrOutboxCorrupt
		}
		_ = binary.Write(&b, binary.LittleEndian, uint32(len(v)))
		b.WriteString(v)
	}
	_ = binary.Write(&b, binary.LittleEndian, s.Confirmed)
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(s.Entries)))
	total := 0
	for _, entry := range s.Entries {
		total += len(entry)
		if len(entry) < 1 || len(entry) > MaxMessageBytes || total > MaxBytes {
			return nil, ErrOutboxCorrupt
		}
		_ = binary.Write(&b, binary.LittleEndian, uint32(len(entry)))
		b.Write(entry)
	}
	sum := crc32.ChecksumIEEE(b.Bytes())
	_ = binary.Write(&b, binary.LittleEndian, sum)
	return b.Bytes(), nil
}
func decodeSnapshot(data []byte) (s Snapshot, err error) {
	if len(data) < len(outboxMagic)+4 || len(data) > maxOutboxSize || string(data[:len(outboxMagic)]) != outboxMagic {
		return s, ErrOutboxCorrupt
	}
	body := data[:len(data)-4]
	if crc32.ChecksumIEEE(body) != binary.LittleEndian.Uint32(data[len(data)-4:]) {
		return s, ErrOutboxCorrupt
	}
	r := bytes.NewReader(body[len(outboxMagic):])
	read := func(max uint32) ([]byte, error) {
		var n uint32
		if e := binary.Read(r, binary.LittleEndian, &n); e != nil {
			return nil, e
		}
		if n < 1 || n > max || uint64(n) > uint64(r.Len()) {
			return nil, ErrOutboxCorrupt
		}
		v := make([]byte, n)
		_, e := io.ReadFull(r, v)
		return v, e
	}
	fields := []*string{&s.ID, &s.Address, &s.Consumer}
	for _, field := range fields {
		v, e := read(512)
		if e != nil {
			return Snapshot{}, ErrOutboxCorrupt
		}
		*field = string(v)
	}
	if _, err := uuid.Parse(s.ID); err != nil || !topic.ValidName(s.Consumer) {
		return Snapshot{}, ErrOutboxCorrupt
	}
	var count uint32
	if binary.Read(r, binary.LittleEndian, &s.Confirmed) != nil || binary.Read(r, binary.LittleEndian, &count) != nil || count > MaxPending || s.Confirmed > ^uint64(0)-uint64(count)-2 {
		return Snapshot{}, ErrOutboxCorrupt
	}
	total := 0
	for range count {
		entry, e := read(MaxMessageBytes)
		if e != nil {
			return Snapshot{}, ErrOutboxCorrupt
		}
		total += len(entry)
		if total > MaxBytes {
			return Snapshot{}, ErrOutboxCorrupt
		}
		s.Entries = append(s.Entries, entry)
	}
	if r.Len() != 0 {
		return Snapshot{}, ErrOutboxCorrupt
	}
	return s, nil
}
