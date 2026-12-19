package vivid

import (
	"errors"
	"fmt"
	"sync"

	"github.com/kercylan98/vivid/internal/serialization"
)

// 系统与资源相关错误。可用 errors.Is 判定并做兜底或日志处理。
var (
	ErrorException                 = RegisterError(-1, "exception")                        // 未分类内部异常
	ErrorNotFound                  = RegisterError(100000, "not found")                    // 资源不存在
	ErrorActorSystemAlreadyStarted = RegisterError(100001, "actor system already started") // 重复 Start
	ErrorActorSystemAlreadyStopped = RegisterError(100002, "actor system already stopped") // 重复 Stop
	ErrorActorSystemStartFailed    = RegisterError(100003, "actor system start failed")    // 启动失败
	ErrorActorSystemStopFailed     = RegisterError(100004, "actor system stop failed")     // 停止失败
	ErrorActorSystemNotStarted     = RegisterError(100005, "actor system not started")     // 系统未启动
	ErrorActorSystemStopped        = RegisterError(100006, "actor system stopped")         // 系统已停止

	ErrorActorDeaded          = RegisterError(100100, "actor deaded")           // Actor 已死亡
	ErrorActorAlreadyExists   = RegisterError(100101, "actor already exists")   // Actor 已存在
	ErrorActorSpawnFailed     = RegisterError(100102, "actor spawn failed")     // Actor 创建失败
	ErrorActorPrelaunchFailed = RegisterError(100103, "actor prelaunch failed") // Actor 预启动失败
)

// Future 与消息相关错误。
var (
	ErrorFutureTimeout             = RegisterError(110000, "future timeout")                               // Result/Wait 超时未收到应答
	ErrorFutureMessageTypeMismatch = RegisterError(110001, "future message type mismatch")                 // 应答类型与泛型声明不一致
	ErrorFutureUnexpected          = RegisterError(110002, "future unexpected error")                      // 收到非预期错误
	ErrorFutureInvalid             = RegisterError(110003, "future invalid", ErrorIllegalArgument)         // 创建时 timeout 非法
	ErrorInvalidMessageLength      = RegisterError(110004, "invalid message length", ErrorIllegalArgument) // 消息长度非法
	ErrorReadMessageBuffer         = RegisterError(110005, "read message buffer failed")                   // 读消息缓冲失败
	ErrorRequestRejected           = RegisterError(110006, "request rejected before delivery")             // 本次请求确定未交给业务处理
	ErrorRequestOutcomeUnknown     = RegisterError(110007, "request outcome is unknown")                   // 本次请求可能已经执行，不可自动重发
)

// 参数、调度与状态相关错误。
var (
	ErrorIllegalArgument      = RegisterError(120000, "illegal argument")                            // 参数无效或缺失
	ErrorCronParse            = RegisterError(120001, "parse cron expression", ErrorIllegalArgument) // Cron 表达式解析失败
	ErrorScheduledTaskExpired = RegisterError(120002, "scheduled task has expired")                  // 调度任务没有未来触发时间
	//ErrorIllegalState            = RegisterError(120003, "illegal state")              // 违反当前状态或上下文
	//ErrorQueueEmpty              = RegisterError(120004, "queue is empty")             // 队列空无法出队
	ErrorScheduledTaskAlreadyExists = RegisterError(120005, "scheduled task already exists") // 当前调度器已保留同名任务
	//ErrorJobIsSuspended          = RegisterError(120006, "job is suspended")           // Job 已挂起时再次挂起
	//ErrorJobIsActive             = RegisterError(120007, "job is active")              // Job 已激活时再次激活
	//ErrorActorRefAddressMismatch = RegisterError(120008, "actor ref address mismatch") // ActorRef 地址不一致
)

// ActorRef 相关错误。
var (
	ErrorRefEmpty          = RegisterError(130001, "actor ref is empty", ErrorNotFound)                             // ActorRef 为空
	ErrorRefFormat         = RegisterError(130002, "actor ref must contain address and path", ErrorIllegalArgument) // 缺少 address 或 path
	ErrorRefInvalidAddress = RegisterError(130003, "actor ref address is invalid", ErrorIllegalArgument)            // 地址非法
	ErrorRefInvalidPath    = RegisterError(130004, "actor ref path is invalid", ErrorIllegalArgument)               // 路径非法
	ErrorRefNilAgent       = RegisterError(130005, "agent ref is nil", ErrorNotFound)                               // AgentRef 为 nil
)

// Remoting 相关错误。
var (
	ErrorRemotingStopped                  = RegisterError(140000, "remoting stopped")                                       // 远程通信已停止
	ErrorRemotingListen                   = RegisterError(140001, "listen failed", ErrorException)                          // 监听失败
	ErrorRemotingAccept                   = RegisterError(140002, "accept endpoint session failed", ErrorException)         // 接受连接失败
	ErrorRemotingEndpointUnableToCreate   = RegisterError(140003, "unable to create endpoint", ErrorActorSpawnFailed)       // 无法创建端点
	ErrorRemotingEndpointSendData         = RegisterError(140004, "failed to send data to remote endpoint")                 // 发送数据到远程端点失败
	ErrorRemotingHandshake                = RegisterError(140005, "handshake negotiation with remote endpoint failed")      // 与远程端点握手协商失败
	ErrorRemotingDialQueueFull            = RegisterError(140006, "outbound dial queue full")                               // 出站拨号等待队列已满
	ErrorRemotingPendingEnvelopsFull      = RegisterError(140007, "remote endpoint pending envelops full")                  // 单地址待发送远程信封已满
	ErrorRemotingTotalPendingEnvelopsFull = RegisterError(140008, "total pending remote envelops full")                     // 系统待发送远程信封总量已满
	ErrorRemotingReceiveOverloaded        = RegisterError(140009, "remote receive capacity exceeded", ErrorRequestRejected) // 接收端未接纳当前信封
)

// Virtual 相关错误。
var (
	ErrorVirtualActorProviderNotFound  = RegisterError(160000, "virtual actor provider not found", ErrorNotFound) // 虚拟 Actor 种类未找到
	ErrorVirtualRecipientException     = RegisterError(160001, "virtual recipient exception", ErrorException)     // 虚拟 Actor 接收者异常，该错误通常是框架内部逻辑错误，正常不应该产生
	ErrorVirtualPendingMessagesFull    = RegisterError(160002, "virtual pending messages full")                   // 等待虚拟 Actor 激活或钝化的消息已满
	ErrorVirtualRouteUnavailable       = RegisterError(160003, "virtual route unavailable")                       // 本次无法解析或确认虚拟目标
	ErrorVirtualRouteOverloaded        = RegisterError(160004, "virtual route concurrency limit exceeded")        // 发送端逻辑投递已满
	ErrorVirtualOutcomeUnknown         = RegisterError(160005, "virtual operation outcome unknown")               // 激活、投递或归属写入结果未知，不能自动重试
	ErrorVirtualOwnershipConflict      = RegisterError(160006, "virtual ownership conflict")                      // 归属比较失败
	ErrorVirtualActorsDraining         = RegisterError(160007, "virtual actors are draining")                     // 本节点不再接纳虚拟激活或业务
	ErrorVirtualStateConflict          = RegisterError(160008, "virtual state conflict")                          // 状态版本或写入实例已失效
	ErrorVirtualStateCapacity          = RegisterError(160009, "virtual state capacity exceeded")                 // 快照或协调存储容量不足
	ErrorVirtualActivationLimitReached = RegisterError(160010, "virtual activation limit reached")                // 本系统保留的逻辑身份登记已满
)

// Gossip 相关错误。
var (
	ErrorGossipScheduleFailed = RegisterError(170000, "gossip schedule failed")                            //  gossip 调度失败
	ErrorGossipRequires       = RegisterError(170001, "gossip missing required dependency", ErrorNotFound) // gossip 缺少必要内容
	ErrorClusterNotEnabled    = RegisterError(170002, "cluster is not enabled")                            // 未启用集群
	ErrorClusterJoinFailed    = RegisterError(170003, "cluster join failed")                               // 所有非本地种子均未接受加入
	ErrorClusterNameMismatch  = RegisterError(170004, "cluster name mismatch")                             // 加入响应的集群名称不匹配
)

// 集群业务存储相关错误。
var (
	ErrorClusterStoreNotEnabled     = RegisterError(190000, "cluster store is not enabled")              // 未配置协调成员
	ErrorClusterStoreUnavailable    = RegisterError(190001, "cluster store is unavailable")              // 未能完成本次一致性操作
	ErrorClusterStoreConflict       = RegisterError(190002, "cluster store revision conflict")           // 键存在性或版本不匹配
	ErrorClusterStoreCapacity       = RegisterError(190003, "cluster store state capacity exceeded")     // 业务存储容量不足
	ErrorClusterStoreOverloaded     = RegisterError(190004, "cluster store operation capacity exceeded") // 本地或远端等待名额已满
	ErrorClusterStoreOutcomeUnknown = RegisterError(190005, "cluster store write outcome is unknown")    // 写入可能已生效，不可盲目重试
)

// Coordination 相关错误。
var (
	ErrorCoordinationNotEnabled          = RegisterError(180000, "coordination is not enabled")                      // 未托管协调节点
	ErrorCoordinationUnavailable         = RegisterError(180001, "coordination is unavailable")                      // 协调节点尚未初始化或已失败
	ErrorCoordinationNotLeader           = RegisterError(180002, "coordination node is not the leader")              // 管理请求未由当前 Leader 接纳
	ErrorCoordinationConflict            = RegisterError(180003, "coordination configuration conflict")              // 预期版本不匹配
	ErrorCoordinationChangeInProgress    = RegisterError(180004, "coordination configuration change is in progress") // 尚有未完成变更
	ErrorCoordinationLearnerNotReady     = RegisterError(180005, "coordination learner is not caught up")            // 新 voter 尚未由本任 Leader 确认追平
	ErrorCoordinationMemberNotRegistered = RegisterError(180006, "coordination member is not registered")            // 目标包含未知初始成员
	ErrorCoordinationOutcomeUnknown      = RegisterError(180007, "coordination configuration outcome is unknown")    // 已开始的变更可能生效
	ErrorCoordinationTimeout             = RegisterError(180008, "coordination configuration wait timed out")        // 管理等待超时
	ErrorCoordinationOverloaded          = RegisterError(180009, "coordination operation capacity exceeded")         // 管理或存储容量不足
)

var (
	_             error                      = (*Error)(nil)
	_             serialization.MessageCodec = (*Error)(nil)
	codeOfError                              = make(map[int32]*Error)
	codeOfErrorMu sync.RWMutex
)

// RegisterError 在全局注册一个错误类型并返回其实例。
//
// code 为唯一错误码，用于跨进程/节点识别；msg 为人类可读描述，会出现在 Error() 中。
// 若 code 已被注册则 panic。返回的 *Error 可安全复用于 errors.Is/As 判定及序列化传播。
// optionalCauses 允许为该错误实例预设置额外的底层 cause 错误（如包装链），这仅用于初始化阶段“链式”挂载已知错误，常规使用应优先通过 .With() 单独包装。
func RegisterError(code int32, msg string, optionalCauses ...error) *Error {
	codeOfErrorMu.Lock()
	defer codeOfErrorMu.Unlock()

	if e, ok := codeOfError[code]; ok {
		panic(fmt.Sprintf("error code %d already registered: %s", code, e.Error()))
	}

	e := &Error{
		code: code,
		msg:  msg,
	}
	// optionalCauses 用于注册时可选附加错误链（如“同属 NotFound”），不改变当前错误的 code 与 message，仅便于 errors.Is/As 命中。
	for _, cause := range optionalCauses {
		e = e.With(cause, WithErrorNotUpdateMessage)
	}
	codeOfError[code] = e
	return e
}

// QueryError 根据错误码从全局注册表查找并返回对应的 *Error。
//
// 若 code 未注册则返回 nil。用于反序列化或跨节点错误码还原为 *Error 实例。
func QueryError(code int32) *Error {
	codeOfErrorMu.RLock()
	defer codeOfErrorMu.RUnlock()

	if e, ok := codeOfError[code]; ok {
		return e
	}
	return nil
}

// Error 可在分布式环境中序列化传播，支持 errors.Is/As 与错误链。
type Error struct {
	code int32  // 错误码
	msg  string // 可读描述
	err  error  // 包装的底层错误（不参与序列化）
}

// Decode implements [serialization.MessageCodec].
func (e *Error) Decode(reader *serialization.Reader, message any) error {
	err := message.(*Error)
	return reader.Read(&err.code, &err.msg)
}

// Encode implements [serialization.MessageCodec].
func (e *Error) Encode(writer *serialization.Writer, message any) error {
	err := message.(*Error)
	return writer.Write(err.code, err.msg).Err()
}

// Error 实现 error 接口，返回格式为 "[vivid: <code>] <msg>" 的字符串。
func (e *Error) Error() string {
	return fmt.Sprintf("[vivid: %d] %s", e.code, e.msg)
}

// GetCode 返回错误的数字码，用于日志、监控或跨节点一致判定。
func (e *Error) GetCode() int32 {
	return e.code
}

// GetMessage 返回错误的可读描述（不含前缀与错误码）。
func (e *Error) GetMessage() string {
	return e.msg
}

type ErrorWithOption func(prev, next *Error)

func WithErrorNotUpdateMessage(prev, next *Error) {
	next.msg = prev.msg
}

// With 包装底层错误 err，生成新的 *Error：msg 变为 "原 msg: err.Error()"，Unwrap 返回 err。
// 若 err 为 nil 则返回接收者本身。用于构建错误链并保留 errors.Is/As 的递归判定。
func (e *Error) With(err error, options ...ErrorWithOption) *Error {
	if err == nil {
		return e
	}
	newError := &Error{
		code: e.code,
		msg:  fmt.Sprintf("%s: %s", e.msg, err.Error()),
		err:  err,
	}
	for _, option := range options {
		option(e, newError)
	}
	return newError
}

// WithMessage 在原有描述后追加一段说明 msg，生成新的 *Error，Unwrap 返回接收者。
// 若 msg 为空则返回接收者本身。不改变错误码，仅丰富可读信息。
func (e *Error) WithMessage(msg string, options ...ErrorWithOption) *Error {
	if msg == "" {
		return e
	}
	newError := &Error{
		code: e.code,
		msg:  fmt.Sprintf("%s: %s", e.msg, msg),
		err:  e,
	}
	for _, option := range options {
		option(e, newError)
	}
	return newError
}

// Unwrap 返回通过 With 包装的底层错误，供 errors.Unwrap 及 errors.Is/As 使用；未包装时返回 nil。
func (e *Error) Unwrap() error {
	return e.err
}

// Is 实现 errors 包中的错误匹配：若 target 为 *Error 则比较错误码；否则对包装链递归调用 errors.Is。
func (e *Error) Is(target error) bool {
	if target == nil {
		return false
	}
	if err, ok := target.(*Error); ok {
		return e.code == err.code
	}
	if e.err != nil {
		return errors.Is(e.err, target)
	}
	return false
}

// As 实现 errors 包中的类型断言：若 target 为 **Error 则赋值为当前 *Error；否则对包装链递归调用 errors.As。
func (e *Error) As(target any) bool {
	if target == nil {
		return false
	}
	if errTarget, ok := target.(**Error); ok {
		*errTarget = e
		return true
	}
	if e.err != nil {
		return errors.As(e.err, target)
	}
	return false
}

// ParseError 解析错误，若 err 为 nil 则返回 nil。若 err 为 *Error 实例则返回该实例，否则返回 ErrorException 包装的实例。
func ParseError(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return ErrorException.With(err)
}

// 业务 Topic 与流处理相关错误。
var (
	ErrorTopicOverloaded     = RegisterError(200000, "topic capacity exceeded")
	ErrorTopicClosed         = RegisterError(200001, "topic subscription closed")
	ErrorTopicOutcomeUnknown = RegisterError(200002, "topic publish outcome is unknown")
	ErrorTopicStale          = RegisterError(200003, "topic target instance changed")
	ErrorStreamConsumed      = RegisterError(200004, "stream already consumed")
)

// 显式可靠投递相关错误。
var (
	ErrorDeliveryOverloaded     = RegisterError(210000, "reliable delivery capacity exceeded")
	ErrorDeliveryClosed         = RegisterError(210001, "reliable delivery closed")
	ErrorDeliveryOutcomeUnknown = RegisterError(210002, "reliable delivery confirmation is unknown")
	ErrorDeliveryStale          = RegisterError(210003, "reliable delivery session expired")
	ErrorDeliveryStorage        = RegisterError(210004, "reliable delivery outbox storage failed")
)

var (
	ErrorMailboxOverloaded           = RegisterError(210005, "actor mailbox capacity exceeded")
	ErrorMailboxAdmissionUnsupported = RegisterError(210006, "mailbox does not support explicit admission")
)

// Actor 异步业务编程相关错误。
var (
	ErrorAsyncOverloaded         = RegisterError(220000, "actor async capacity exceeded")
	ErrorAsyncClosed             = RegisterError(220001, "actor async lifetime ended")
	ErrorAsyncCompleted          = RegisterError(220002, "async reply already completed")
	ErrorAsyncMailboxUnsupported = RegisterError(220003, "mailbox does not support async continuations")
)

// Router 与临时服务发现相关错误。
var (
	ErrorRouterNoRoutees          = RegisterError(230000, "router has no available routees")
	ErrorRouterSelection          = RegisterError(230001, "router target selection failed")
	ErrorRouterBroadcastAsk       = RegisterError(230002, "router broadcast does not support Ask")
	ErrorServiceOverloaded        = RegisterError(230003, "service registry capacity exceeded")
	ErrorServiceStale             = RegisterError(230004, "service registration or node instance changed")
	ErrorServiceIncomplete        = RegisterError(230005, "service discovery is incomplete")
	ErrorServiceAlreadyRegistered = RegisterError(230006, "actor service already registered")
)
