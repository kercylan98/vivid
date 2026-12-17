// Package clusterstore 提供协调状态机、本地持久化和已登记成员 Raft 运行时，不提供集群唯一执行保证。
package clusterstore

import (
	"bytes"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/kercylan98/vivid"
)

const (
	maxKeyBytes   = 1024
	maxValueBytes = 1 << 20
	maxEntries    = 1 << 16
	maxStateBytes = 32 << 20 // 键和值的累计字节，不代表实际堆内存上限
)

var (
	ErrInvalidCommand = errors.New("invalid coordination command")
	ErrInvalidIndex   = errors.New("coordination index must advance by one")
	ErrCapacity       = errors.New("coordination state capacity exceeded")
)

type Operation uint8

const (
	Noop Operation = iota // 共识日志中的空操作及配置记录仍推进应用位置
	Put
	Delete
	RegisterMembers      // 追加稳定成员登记，不授予投票或通信资格
	ReserveLearner       // 不可替换的待接纳身份预留，不切换运行时角色
	UpdateVirtualSession // 所有者会话续约或永久封禁，封禁后不可恢复
	SetMemberReplacement // 保存或取消显式成员替换意图，不授予角色
	SaveVirtualState     // 在归属、会话与状态版本仍有效时提交业务快照
	BusinessPut          // 命名空间内业务 KV 的创建或版本比较更新
	BusinessDelete       // 仅删除匹配非零版本的业务 KV
)

// Command 的比较与写入属于同一次状态转换；普通写入比较目标键版本，0要求不存在。
// ReserveLearner比较登记依据且只能首次预留；Value在Apply期间不得修改，成功后保存副本。
type Command struct {
	Operation        Operation
	Key              string
	Value            []byte
	ExpectedRevision uint64
}

// Record 的 Revision 来自成功写入的日志位置，删除后重建不会复用旧版本。
type Record struct {
	Value    []byte
	Revision uint64
}

// Result 记录单条已提交命令的执行结果；比较失败及容量不足也消耗该日志位置。
type Result struct {
	Applied  bool
	Revision uint64 // 当前记录的版本，键不存在时为 0
	Err      error
}

// Store 由共识应用流程串行使用，不得将本地 Get 当成线性一致读取。
// 零值可用，使用后不可复制；不访问时间、随机数、网络或用户回调，副本按相同日志得到相同结果。
type Store struct {
	manifest        [32]byte
	limits          vivid.ClusterStorageOptions
	records         map[string]Record
	index           uint64
	bytes           int
	businessBytes   int // 业务 KV 独立计量，不消耗协调状态额度
	businessEntries int
	reservations    []string // 仅索引不可替换预留；恢复与身份核对不扫描普通业务记录
	fences          []string // 按封禁位置递增，快照恢复时重建
	owned           map[[16]byte]map[string]struct{}
}

// Index 返回已经消费的日志位置，包含未改变记录的命令。
func (s *Store) Index() uint64 { return s.index }

// Get 返回值副本，调用方修改不会影响后续应用或快照。
func (s *Store) Get(key string) (Record, bool) {
	record, exists := s.records[key]
	record.Value = bytes.Clone(record.Value)
	return record, exists
}

// Apply 仅接收顺序提交的日志；索引或命令格式错误不推进位置，应由调用方停止应用并报告。
// 业务比较失败与容量不足通过 Result 返回，仍推进位置，不能回退并重新执行该日志。
func (s *Store) Apply(index uint64, command Command) (Result, error) {
	if index == 0 || s.index == ^uint64(0) || index != s.index+1 {
		return Result{}, ErrInvalidIndex
	}
	if err := validateCommand(command); err != nil {
		return Result{}, err
	}
	s.index = index
	if command.Operation == Noop {
		return Result{Applied: true}, nil
	}
	if command.Operation == ReserveLearner {
		return s.applyLearnerReservation(command), nil
	}
	if command.Operation == SetMemberReplacement {
		return s.applyMemberReplacement(command), nil
	}
	current, exists := s.records[command.Key]
	result := Result{Revision: current.Revision}
	if current.Revision != command.ExpectedRevision {
		return result, nil
	}
	if command.Operation == UpdateVirtualSession && !s.validVirtualSessionTransition(current, exists, command.Value) {
		return result, nil
	}
	// 认领可能在封禁之前发出、归属释放后才提交，必须在同一次应用中检查目标会话。
	if command.Operation == Put && strings.HasPrefix(command.Key, virtualOwnershipPrefix) && !s.acceptVirtualOwner(command.Value) {
		return result, nil
	}
	if command.Operation == SaveVirtualState && !s.acceptVirtualState(command) {
		return result, nil
	}
	if command.Operation == RegisterMembers && exists {
		if !extendsMemberRegistration(current.Value, command.Value) {
			result.Err = ErrMemberRegistrationConflict
			return result, nil
		}
	}
	if command.Operation == Delete || command.Operation == BusinessDelete {
		if exists {
			if strings.HasPrefix(command.Key, virtualOwnershipPrefix) {
				s.indexOwnership(command.Key, current.Value, nil)
			}
			s.removeRecord(command.Key)
		}
		return Result{Applied: true}, nil
	}
	newBytes := s.bytes + len(command.Value) - len(current.Value)
	if !exists {
		newBytes += len(command.Key)
	}
	business := command.Operation == BusinessPut
	limits := s.storagePolicy()
	if business && len(command.Value) > limits.ValueBytes || command.Operation == SaveVirtualState && len(command.Value)-virtualStateHeader > limits.ActorStateBytes {
		result.Err = ErrCapacity
		return result, nil
	}
	// 普通应用已取得 current，不为额度隔离重复查询记录表。
	if business && (s.businessBytes+newBytes-s.bytes > limits.Bytes || !exists && s.businessEntries >= limits.Entries) ||
		!business && (newBytes-s.businessBytes > maxStateBytes || !exists && len(s.records)-s.businessEntries >= maxEntries) {
		result.Err = ErrCapacity
		return result, nil
	}
	if s.records == nil {
		s.records = make(map[string]Record)
	}
	s.records[command.Key] = Record{Value: bytes.Clone(command.Value), Revision: index}
	if business {
		s.businessBytes += newBytes - s.bytes
		if !exists {
			s.businessEntries++
		}
	}
	s.bytes = newBytes
	if command.Operation == Put && strings.HasPrefix(command.Key, virtualOwnershipPrefix) {
		s.indexOwnership(command.Key, current.Value, command.Value)
	}
	if command.Operation == UpdateVirtualSession && command.Value[16] == 1 {
		s.recordFence(command.Key)
	}
	return Result{Applied: true, Revision: index}, nil
}

func (s *Store) removeRecord(key string) {
	cost := len(key) + len(s.records[key].Value)
	s.bytes -= cost
	if strings.HasPrefix(key, businessPrefix) {
		s.businessBytes -= cost
		s.businessEntries--
	}
	delete(s.records, key)
}

func validateCommand(command Command) error {
	switch command.Operation {
	case Noop:
		if command.Key != "" || len(command.Value) != 0 || command.ExpectedRevision != 0 {
			return ErrInvalidCommand
		}
	case Put, Delete:
		if reservedCoordinationKey(command.Key) || !validKey(command.Key) || len(command.Value) > maxValueBytes || command.Operation == Delete && len(command.Value) != 0 {
			return ErrInvalidCommand
		}
	case BusinessPut, BusinessDelete:
		if !validBusinessKey(command.Key) || len(command.Value) > maxValueBytes || command.Operation == BusinessDelete && (len(command.Value) != 0 || command.ExpectedRevision == 0) {
			return ErrInvalidCommand
		}
	case RegisterMembers:
		if command.Key != memberRegistrationKey || !validMemberRegistration(command.Value) {
			return ErrInvalidCommand
		}
	case ReserveLearner:
		reservation, err := decodeLearnerReservation(command.Value)
		if err != nil || command.Key != learnerReservationKey(reservation.ID) || command.ExpectedRevision != reservation.RegistrationRevision {
			return ErrInvalidCommand
		}
	case SetMemberReplacement:
		if command.Key != memberReplacementKey {
			return ErrInvalidCommand
		}
		if _, err := decodeMemberReplacement(command.Value); err != nil {
			return err
		}
	case SaveVirtualState:
		if !validVirtualStateCommand(command.Key, command.Value) {
			return ErrInvalidCommand
		}
	case UpdateVirtualSession:
		session, err := decodeVirtualSession(command.Value)
		if err != nil || command.Key != VirtualSessionKey(session.Owner.InstanceID) || session.Fenced && command.ExpectedRevision == 0 {
			return ErrInvalidCommand
		}
	default:
		return ErrInvalidCommand
	}
	return nil
}

func validKey(key string) bool {
	return len(key) > 0 && len(key) <= maxKeyBytes && utf8.ValidString(key)
}
