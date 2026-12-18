package observability

// NormalizeMetricLayer 只允许框架定义的固定阶段层参与指标分组。
// 诊断事件仍可保留有长度上限的原始 Layer；地址和业务身份不能扩张指标维度。
func NormalizeMetricLayer(layer string) string {
	switch layer {
	case "", "other", "mailbox", "handler", "producer", "consumer", "subscription", "publisher",
		"delivery.attempt", "store.get", "store.write", "raft.read", "raft.execute", "raft.apply", "raft.wal", "raft.consensus",
		"virtual.create", "virtual.activation", "virtual.discovery", "virtual.route", "virtual.lookup", "virtual.delivery", "virtual.state.restore", "virtual.state.save":
		return layer
	default:
		return "other"
	}
}
