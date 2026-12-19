// Package observability 提供独立于 Actor 邮箱、网络和可视化工具的有界观测存储。
package observability

import (
	"context"
	"encoding/hex"
	"time"
)

type Mode uint8

const (
	Off Mode = iota
	Metrics
	Diagnostics
	Trace
)

// TraceContext 只承载观测身份，不用于请求匹配、认证或执行授权。
type TraceContext struct {
	TraceID      [16]byte `json:"traceId"`
	SpanID       [8]byte  `json:"spanId"`
	ParentSpanID [8]byte  `json:"parentSpanId,omitempty"`
	Flags        byte     `json:"flags"`
}

func (c TraceContext) IsValid() bool       { return c.TraceID != [16]byte{} && c.SpanID != [8]byte{} }
func (c TraceContext) IsSampled() bool     { return c.IsValid() && c.Flags&1 != 0 }
func (c TraceContext) TraceString() string { return hex.EncodeToString(c.TraceID[:]) }
func (c TraceContext) SpanString() string  { return hex.EncodeToString(c.SpanID[:]) }

type Kind string

const (
	KindMessage   Kind = "message"
	KindRequest   Kind = "request"
	KindActor     Kind = "actor"
	KindAsync     Kind = "async"
	KindScheduler Kind = "scheduler"
	KindRemoting  Kind = "remoting"
	KindVirtual   Kind = "virtual"
	KindStore     Kind = "store"
	KindDelivery  Kind = "delivery"
	KindTopic     Kind = "topic"
	KindSystem    Kind = "system"
	KindRouter    Kind = "router"
	KindService   Kind = "service"
)

type Phase string

const (
	PhaseSend        Phase = "send"
	PhaseRoute       Phase = "route"
	PhaseActivate    Phase = "activate"
	PhaseAdmission   Phase = "admission"
	PhaseEnqueue     Phase = "enqueue"
	PhaseStart       Phase = "start"
	PhaseReturn      Phase = "return"
	PhaseReply       Phase = "reply"
	PhaseComplete    Phase = "complete"
	PhaseTimeout     Phase = "timeout"
	PhaseCancel      Phase = "cancel"
	PhaseReject      Phase = "reject"
	PhaseDiscard     Phase = "discard"
	PhaseAsyncWait   Phase = "async_wait"
	PhaseAsyncReady  Phase = "async_ready"
	PhaseAsyncResume Phase = "async_resume"
	PhaseSchedule    Phase = "schedule"
	PhaseTrigger     Phase = "trigger"
	PhaseEncode      Phase = "encode"
	PhaseWrite       Phase = "write"
	PhaseReceive     Phase = "receive"
	PhaseRestore     Phase = "restore"
	PhaseOwnership   Phase = "ownership"
	PhaseStateSave   Phase = "state_save"
	PhaseConsensus   Phase = "consensus"
	PhasePersist     Phase = "persist"
	PhaseCommit      Phase = "commit"
	PhaseSpawn       Phase = "spawn"
	PhaseRestart     Phase = "restart"
	PhaseStop        Phase = "stop"
	PhasePause       Phase = "pause"
	PhaseResume      Phase = "resume"
)

type Outcome string

const (
	OutcomePending   Outcome = "pending"
	OutcomeOK        Outcome = "ok"
	OutcomeError     Outcome = "error"
	OutcomeUnknown   Outcome = "unknown"
	OutcomeRejected  Outcome = "rejected"
	OutcomeCancelled Outcome = "cancelled"
	OutcomeTimeout   Outcome = "timeout"
	OutcomeDiscarded Outcome = "discarded"
	OutcomeLate      Outcome = "late"
	OutcomeUnhandled Outcome = "unhandled"
)

// Reason 为低基数原因码，不保存错误文本。
type Reason string

const (
	ReasonNone        Reason = ""
	ReasonOther       Reason = "other"
	ReasonCapacity    Reason = "capacity"
	ReasonStopped     Reason = "stopped"
	ReasonTimeout     Reason = "timeout"
	ReasonCancelled   Reason = "cancelled"
	ReasonUnavailable Reason = "unavailable"
	ReasonNoRoute     Reason = "no_route"
	ReasonOwnership   Reason = "ownership"
	ReasonCodec       Reason = "codec"
	ReasonTransport   Reason = "transport"
	ReasonPanic       Reason = "panic"
	ReasonUnsupported Reason = "unsupported"
	ReasonNotFound    Reason = "not_found"
)

// Event 全部字段为值；不接收业务消息、error 对象或任意属性 map。
// Duration 由事实发生节点的单调时钟测量，At 仅用于展示时间线。
type Event struct {
	Group        [32]byte                    `json:"group"`
	Generation   uint64                      `json:"generation,omitempty"`
	Sequence     uint64                      `json:"sequence"`
	SystemID     string                      `json:"systemId"`
	Context      TraceContext                `json:"context"`
	ParentSpanID [8]byte                     `json:"parentSpanId,omitempty"`
	RequestID    string                      `json:"requestId,omitempty"`
	MessageID    string                      `json:"messageId,omitempty"`
	AttemptID    string                      `json:"attemptId,omitempty"`
	Links        [MaxEventLinks]TraceContext `json:"links,omitempty"`
	LinkCount    uint8                       `json:"linkCount,omitempty"`
	LinksDropped uint32                      `json:"linksDropped,omitempty"`
	Peer         string                      `json:"peer,omitempty"`
	Layer        string                      `json:"layer,omitempty"`
	ActorID      string                      `json:"actorId,omitempty"`
	ActorPath    string                      `json:"actorPath,omitempty"`
	ActorType    string                      `json:"actorType,omitempty"`
	MessageType  string                      `json:"messageType,omitempty"`
	Kind         Kind                        `json:"kind"`
	Phase        Phase                       `json:"phase"`
	Outcome      Outcome                     `json:"outcome"`
	Reason       Reason                      `json:"reason,omitempty"`
	At           time.Time                   `json:"at"`
	Duration     time.Duration               `json:"durationNanoseconds,omitempty"`
	Terminal     bool                        `json:"terminal,omitempty"`
	Value        int64                       `json:"value,omitempty"`
}

type Availability string

const (
	Available   Availability = "available"
	Disabled    Availability = "disabled"
	NotObserved Availability = "not_observed"
	NotSampled  Availability = "not_sampled"
	Evicted     Availability = "evicted"
	Stale       Availability = "stale"
	Unsupported Availability = "unsupported"
	Closed      Availability = "closed"
)

// ActorSnapshot 由运行时发布值副本；未知队列能力用 QueueKnown=false 表达。
type ActorSnapshot struct {
	RouterKnown      bool                      `json:"routerKnown"`
	Router           RouterState               `json:"router"`
	Mailbox          MailboxPressure           `json:"mailbox"`
	Async            AsyncPressure             `json:"async"`
	Scheduler        SchedulerPressure         `json:"scheduler"`
	RecentErrors     [MaxActorErrors]ErrorFact `json:"recentErrors"`
	ErrorCount       uint8                     `json:"errorCount"`
	SystemID         string                    `json:"systemId"`
	InstanceID       string                    `json:"instanceId"`
	Path             string                    `json:"path"`
	Type             string                    `json:"type,omitempty"`
	Epoch            uint64                    `json:"epoch"`
	Lifecycle        string                    `json:"lifecycle"`
	Stage            string                    `json:"stage,omitempty"`
	Reason           Reason                    `json:"reason,omitempty"`
	UpdatedAt        time.Time                 `json:"updatedAt"`
	ProcessingSince  time.Time                 `json:"processingSince,omitempty"`
	CurrentMessage   string                    `json:"currentMessage,omitempty"`
	CurrentRequestID string                    `json:"currentRequestId,omitempty"`
	CurrentTrace     TraceContext              `json:"currentTrace"`
	DepthKnown       bool                      `json:"depthKnown"`
	Pending          int64                     `json:"pending,omitempty"`
	QueueCapacity    int64                     `json:"queueCapacity,omitempty"`
	AsyncPending     int                       `json:"asyncPending,omitempty"`
	Paused           bool                      `json:"paused"`
	VirtualKind      string                    `json:"virtualKind,omitempty"`
	VirtualName      string                    `json:"virtualName,omitempty"`
	Group            [32]byte                  `json:"group"`
	Generation       uint64                    `json:"generation,omitempty"`
}

type RequestSnapshot struct {
	RequestID    string       `json:"requestId"`
	Context      TraceContext `json:"context"`
	ActorID      string       `json:"actorId,omitempty"`
	ActorPath    string       `json:"actorPath,omitempty"`
	MessageType  string       `json:"messageType,omitempty"`
	FirstAt      time.Time    `json:"firstAt"`
	UpdatedAt    time.Time    `json:"updatedAt"`
	LastSequence uint64       `json:"lastSequence"`
	Phase        Phase        `json:"phase"`
	Outcome      Outcome      `json:"outcome"`
	Reason       Reason       `json:"reason,omitempty"`
	Terminal     bool         `json:"terminal"`
	Availability Availability `json:"availability"`
}

// Query.Cursor 是本系统的事件序号；分页是不断更新的本地视图，不是固定业务快照。
// ScanLimit 默认且最大为 4096，包含过期、失效和不匹配过滤器的索引项。
type Query struct {
	Cursor    uint64
	Limit     int
	ScanLimit int
	RequestID string
	ActorID   string
	ActorPath string
	TraceID   [16]byte
}

type EventPage struct {
	Events       []Event      `json:"events"`
	NextCursor   uint64       `json:"nextCursor"`
	Availability Availability `json:"availability"`
	Truncated    bool         `json:"truncated"`
	Scanned      int          `json:"scanned"`
	Coverage     Coverage     `json:"coverage"`
}

type RequestPage struct {
	Requests     []RequestSnapshot `json:"requests"`
	NextCursor   uint64            `json:"nextCursor"`
	Availability Availability      `json:"availability"`
	Truncated    bool              `json:"truncated"`
	Scanned      int               `json:"scanned"`
	Coverage     Coverage          `json:"coverage"`
}

type Coverage struct {
	TruncatedStrings uint64    `json:"truncatedStrings"`
	Recorded         uint64    `json:"recorded"`
	SampledOut       uint64    `json:"sampledOut"`
	UnsampledErrors  uint64    `json:"unsampledErrors"`
	Dropped          uint64    `json:"dropped"`
	Evicted          uint64    `json:"evicted"`
	Expired          uint64    `json:"expired"`
	ActorEvicted     uint64    `json:"actorEvicted"`
	RequestEvicted   uint64    `json:"requestEvicted"`
	PressureEvicted  uint64    `json:"pressureEvicted"`
	PressureDropped  uint64    `json:"pressureDropped"`
	SeriesOverflow   uint64    `json:"seriesOverflow"`
	ExportDropped    uint64    `json:"exportDropped"`
	ExportErrors     uint64    `json:"exportErrors"`
	Exported         uint64    `json:"exported"`
	BufferItems      int       `json:"bufferItems"`
	BufferBytes      int       `json:"bufferBytes"`
	OldestAt         time.Time `json:"oldestAt,omitempty"`
}

// MetricSnapshot.Buckets 为非累计桶，最后一桶为 +Inf；边界单位为纳秒。
type MetricSnapshot struct {
	Kind          Kind     `json:"kind"`
	Phase         Phase    `json:"phase"`
	Layer         string   `json:"layer"` // 只取 NormalizeMetricLayer 的固定值
	Outcome       Outcome  `json:"outcome"`
	Reason        Reason   `json:"reason,omitempty"`
	Count         uint64   `json:"count"`
	DurationCount uint64   `json:"durationCount"`
	DurationSum   int64    `json:"durationSumNanoseconds"`
	DurationMax   int64    `json:"durationMaxNanoseconds"`
	Bounds        []int64  `json:"boundsNanoseconds"`
	Buckets       []uint64 `json:"buckets"`
}

type Snapshot struct {
	SystemID     string             `json:"systemId"`
	Mode         Mode               `json:"mode"`
	Availability Availability       `json:"availability"`
	At           time.Time          `json:"at"`
	Coverage     Coverage           `json:"coverage"`
	Metrics      []MetricSnapshot   `json:"metrics"`
	Actors       []ActorSnapshot    `json:"actors"`
	Requests     []RequestSnapshot  `json:"requests"`
	Pressures    []PressureSnapshot `json:"pressures"`
}

// Exporter 仅由独立工作协程调用。实现应响应 ctx 取消；忽略取消只会占住该 worker。
type Exporter interface {
	Export(context.Context, []Event) error
}

type Options struct {
	Classifiers    TypeClassifiers
	MaxPressures   int
	Mode           Mode
	SampleRate     float64
	SystemID       string
	MaxEvents      int
	MaxBytes       int
	MaxActors      int // 默认且最大 4096；限制查询复制和索引维护的工作量
	MaxRequests    int // 默认且最大 4096；有序查询索引最多为此值的两倍
	MaxSeries      int
	MaxStringBytes int // 只截断显示文本；索引身份和路径另受 MaxIdentityBytes 限制
	TTL            time.Duration
	DurationBounds []time.Duration
	Exporters      []Exporter
	ExportQueue    int
}
