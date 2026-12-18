package observability

import "time"

const MaxEventLinks = 4
const MaxActorErrors = 4

// PauseReason 表示可同时成立的已知事实，不推断 Pause 调用来自业务还是监督。
type PauseReason uint8

const (
	PauseMailbox PauseReason = 1 << iota
	PauseAsyncWait
)

type QueuePressure struct {
	Availability  Availability `json:"availability"`
	UpdatedAt     time.Time    `json:"updatedAt"`
	Pending       int64        `json:"pending"`
	Capacity      int64        `json:"capacity"`
	CapacityKnown bool         `json:"capacityKnown"`
	OldestAt      time.Time    `json:"oldestAt,omitempty"`
	OldestKnown   bool         `json:"oldestKnown"`
}
type MailboxPressure struct {
	Availability     Availability  `json:"availability"`
	UpdatedAt        time.Time     `json:"updatedAt"`
	User             QueuePressure `json:"user"`
	System           QueuePressure `json:"system"`
	Continuation     QueuePressure `json:"continuation"`
	Paused           bool          `json:"paused"`
	PauseReasons     PauseReason   `json:"pauseReasons"`
	PauseSourceKnown bool          `json:"pauseSourceKnown"`
}

// AsyncPressure.Pending/Running/Ready 汇总本Context尚未释放的全部epoch。
// Capacity是当前epoch既有准入额度；重启旧worker未退出时，Pending可大于Capacity。
// Running统计未退出Task，不代表正在占用CPU；Ready统计已选定但尚未消费的结果。
type AsyncPressure struct {
	Availability Availability `json:"availability"`
	UpdatedAt    time.Time    `json:"updatedAt"`
	Pending      int64        `json:"pending"`
	Capacity     int64        `json:"capacity"`
	Running      int64        `json:"running"`
	Ready        int64        `json:"ready"`
	RunningKnown bool         `json:"runningKnown"`
	ReadyKnown   bool         `json:"readyKnown"`
}
type SchedulerPressure struct {
	Availability Availability `json:"availability"`
	UpdatedAt    time.Time    `json:"updatedAt"`
	Tasks        int64        `json:"tasks"`
	EarliestDue  time.Time    `json:"earliestDue,omitempty"`
	DueKnown     bool         `json:"dueKnown"`
}
type ErrorFact struct {
	At        time.Time    `json:"at"`
	Kind      Kind         `json:"kind"`
	Phase     Phase        `json:"phase"`
	Outcome   Outcome      `json:"outcome"`
	Reason    Reason       `json:"reason"`
	Context   TraceContext `json:"context"`
	RequestID string       `json:"requestId,omitempty"`
	MessageID string       `json:"messageId,omitempty"`
}

type PressureComponent string

const (
	PressureRemotingOutbound  PressureComponent = "remoting.outbound"
	PressureRemotingReceive   PressureComponent = "remoting.receive"
	PressureDeliveryProducer  PressureComponent = "delivery.producer"
	PressureDeliveryConsumer  PressureComponent = "delivery.consumer"
	PressureTopicSubscription PressureComponent = "topic.subscription"
	PressureStoreQueue        PressureComponent = "store.queue"
	PressureStorePersist      PressureComponent = "store.persist"
)

type AgeOrigin string

const (
	AgeAdmitted AgeOrigin = "admitted"
	AgeRestored AgeOrigin = "restored"
	AgeUnknown  AgeOrigin = "unknown"
)

// PressureSnapshot 只承载发布点的值；未知维度不能作为零容量或零占用解释。
type PressureSnapshot struct {
	Component          PressureComponent `json:"component"`
	InstanceID         string            `json:"instanceId"`
	Peer               string            `json:"peer,omitempty"`
	Group              [32]byte          `json:"group"`
	UpdatedAt          time.Time         `json:"updatedAt"`
	Availability       Availability      `json:"availability"`
	PendingItems       int64             `json:"pendingItems"`
	PendingBytes       int64             `json:"pendingBytes"`
	CapacityItems      int64             `json:"capacityItems"`
	CapacityBytes      int64             `json:"capacityBytes"`
	EncodedItems       int64             `json:"encodedItems"`
	EncodedBytes       int64             `json:"encodedBytes"`
	ItemsKnown         bool              `json:"itemsKnown"`
	BytesKnown         bool              `json:"bytesKnown"`
	CapacityItemsKnown bool              `json:"capacityItemsKnown"`
	CapacityBytesKnown bool              `json:"capacityBytesKnown"`
	EncodedKnown       bool              `json:"encodedKnown"`
	OldestAt           time.Time         `json:"oldestAt,omitempty"`
	OldestKnown        bool              `json:"oldestKnown"`
	AgeOrigin          AgeOrigin         `json:"ageOrigin"`
}
type pressureKey struct {
	component PressureComponent
	id        string
}

func validPressureComponent(c PressureComponent) bool {
	switch c {
	case PressureRemotingOutbound, PressureRemotingReceive, PressureDeliveryProducer, PressureDeliveryConsumer, PressureTopicSubscription, PressureStoreQueue, PressureStorePersist:
		return true
	}
	return false
}

// UpdatePressure 的索引身份不截断；只有固定数量的本地资源可以占据诊断登记。
// 已有身份的数值更新为 O(1)；查询目录建成后，身份增删移动最多 MaxPressures 个目录项。
// 不调用资源拥有者、网络或业务回调。
func (o *Observer) UpdatePressure(s PressureSnapshot) {
	if !o.Enabled() {
		return
	}
	valid := validPressureComponent(s.Component) && s.InstanceID != "" && validIdentity(s.InstanceID) && s.PendingItems >= 0 && s.PendingBytes >= 0 && s.CapacityItems >= 0 && s.CapacityBytes >= 0 && s.EncodedItems >= 0 && s.EncodedBytes >= 0
	if s.ItemsKnown && s.EncodedKnown && s.EncodedItems > s.PendingItems {
		valid = false
	}
	if s.OldestKnown && s.ItemsKnown && s.PendingItems > 0 && s.OldestAt.IsZero() {
		valid = false
	}
	if s.AgeOrigin != "" && s.AgeOrigin != AgeAdmitted && s.AgeOrigin != AgeRestored && s.AgeOrigin != AgeUnknown {
		valid = false
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.closed.Load() {
		return
	}
	if !valid {
		o.coverage.PressureDropped++
		return
	}
	s.InstanceID = o.retainTextLocked(s.InstanceID)
	s.Peer = o.textLocked(s.Peer)
	if s.UpdatedAt.IsZero() {
		s.UpdatedAt = time.Now()
	}
	if s.Availability == "" {
		s.Availability = Available
	}
	if s.AgeOrigin == "" {
		s.AgeOrigin = AgeUnknown
	}
	key := pressureKey{s.Component, s.InstanceID}
	position := o.pressurePositions[key]
	newIdentity := position == nil
	if position == nil && len(o.pressures) >= o.options.MaxPressures {
		position = o.pressureOrder.Front()
		old := position.Value.(pressureKey)
		o.removePressureDirectoryLocked(old)
		delete(o.pressures, old)
		delete(o.pressurePositions, old)
		position.Value = key
		o.coverage.PressureEvicted++
	}
	if position == nil {
		position = o.pressureOrder.PushBack(key)
	} else {
		o.pressureOrder.MoveToBack(position)
	}
	o.pressurePositions[key] = position
	o.pressures[key] = s
	if newIdentity {
		o.insertPressureDirectoryLocked(key)
	}
}

func (o *Observer) RemovePressure(component PressureComponent, instanceID string) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	key := pressureKey{component, instanceID}
	delete(o.pressures, key)
	if position := o.pressurePositions[key]; position != nil {
		o.removePressureDirectoryLocked(key)
		o.pressureOrder.Remove(position)
		delete(o.pressurePositions, key)
	}
}

func (o *Observer) pressureSnapshotsLocked(now time.Time) []PressureSnapshot {
	rows := make([]PressureSnapshot, 0, len(o.pressures))
	for _, row := range o.pressures {
		if row.Availability == Available && now.Sub(row.UpdatedAt) > o.options.TTL {
			row.Availability = Stale
		}
		rows = append(rows, row)
	}
	return rows
}
