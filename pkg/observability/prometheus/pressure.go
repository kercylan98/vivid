package prometheus

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"slices"

	"github.com/kercylan98/vivid/pkg/observability"
)

type pressureAggregate struct {
	values         [7]float64
	known          [7]int
	unknown        [7]int
	sources, stale int
}

var pressureFields = [7]string{"pending_items", "pending_bytes", "capacity_items", "capacity_bytes", "encoded_items", "encoded_bytes", "oldest_age_seconds"}

// 只按固定组件聚合，地址、实例和业务键不进入指标标签。
// 对未知/过期来源单独计数，部分覆盖总数不解释成完整系统容量。
func renderPressures(out *bytes.Buffer, snapshot observability.Snapshot) error {
	groups := make(map[string]*pressureAggregate)
	add := func(component string, row observability.PressureSnapshot) error {
		a := groups[component]
		if a == nil {
			a = &pressureAggregate{}
			groups[component] = a
		}
		a.sources++
		if row.Availability != observability.Available {
			a.stale++
			return nil
		}
		values := [7]float64{float64(row.PendingItems), float64(row.PendingBytes), float64(row.CapacityItems), float64(row.CapacityBytes), float64(row.EncodedItems), float64(row.EncodedBytes), 0}
		known := [7]bool{row.ItemsKnown, row.BytesKnown, row.CapacityItemsKnown, row.CapacityBytesKnown, row.EncodedKnown, row.EncodedKnown, row.OldestKnown}
		if row.OldestKnown && !row.OldestAt.IsZero() {
			values[6] = max(0, snapshot.At.Sub(row.OldestAt).Seconds())
		}
		for i, v := range values {
			if !known[i] {
				a.unknown[i]++
				continue
			}
			if v < 0 || math.IsInf(v, 0) || math.IsNaN(v) {
				return errors.New("observability/prometheus: invalid pressure")
			}
			a.known[i]++
			if i == 6 {
				a.values[i] = max(a.values[i], v)
			} else {
				a.values[i] += v
			}
		}
		return nil
	}
	for _, row := range snapshot.Pressures {
		component := string(row.Component)
		switch row.Component {
		case observability.PressureRemotingOutbound, observability.PressureRemotingReceive, observability.PressureDeliveryProducer, observability.PressureDeliveryConsumer, observability.PressureTopicSubscription, observability.PressureStoreQueue, observability.PressureStorePersist:
		default:
			component = "other"
		}
		if err := add(component, row); err != nil {
			return err
		}
	}
	for _, actor := range snapshot.Actors {
		if actor.Lifecycle == "stopped" || actor.Lifecycle == "killed" {
			continue
		}
		for _, queue := range []struct {
			name string
			q    observability.QueuePressure
		}{{"mailbox.user", actor.Mailbox.User}, {"mailbox.system", actor.Mailbox.System}, {"mailbox.continuation", actor.Mailbox.Continuation}} {
			q := queue.q
			if err := add(queue.name, observability.PressureSnapshot{Availability: q.Availability, UpdatedAt: q.UpdatedAt, PendingItems: q.Pending, ItemsKnown: q.Availability == observability.Available, CapacityItems: q.Capacity, CapacityItemsKnown: q.CapacityKnown, OldestAt: q.OldestAt, OldestKnown: q.OldestKnown}); err != nil {
				return err
			}
		}
		if err := add("async", observability.PressureSnapshot{Availability: actor.Async.Availability, UpdatedAt: actor.Async.UpdatedAt, PendingItems: actor.Async.Pending, ItemsKnown: actor.Async.Availability == observability.Available, CapacityItems: actor.Async.Capacity, CapacityItemsKnown: actor.Async.Availability == observability.Available}); err != nil {
			return err
		}
		if err := add("scheduler", observability.PressureSnapshot{Availability: actor.Scheduler.Availability, UpdatedAt: actor.Scheduler.UpdatedAt, PendingItems: actor.Scheduler.Tasks, ItemsKnown: actor.Scheduler.Availability == observability.Available}); err != nil {
			return err
		}
	}
	keys := make([]string, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	for _, key := range keys {
		a := groups[key]
		fmt.Fprintf(out, "vivid_observation_pressure_sources{component=%q} %d\nvivid_observation_pressure_stale_sources{component=%q} %d\n", key, a.sources, key, a.stale)
		for i, field := range pressureFields {
			fmt.Fprintf(out, "vivid_observation_pressure_%s_known_sources{component=%q} %d\nvivid_observation_pressure_%s_unknown_sources{component=%q} %d\n", field, key, a.known[i], field, key, a.unknown[i])
			if a.known[i] > 0 {
				fmt.Fprintf(out, "vivid_observation_pressure_%s{component=%q} %g\n", field, key, a.values[i])
			}
		}
	}
	return nil
}
