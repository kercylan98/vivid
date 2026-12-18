package observability

import (
	"fmt"
	"strings"
	"testing"
	"unsafe"
)

func TestRetainedTextTakesOwnershipOnceWithinFixedCache(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Diagnostics})
	large := strings.Repeat("a", 1<<20)
	source := large[123:140]
	o.mu.Lock()
	first := o.retainTextLocked(source)
	second := o.retainTextLocked(source)
	if unsafe.StringData(first) == unsafe.StringData(source) {
		t.Fatal("retained text still aliases the caller's large storage")
	}
	if unsafe.StringData(first) != unsafe.StringData(second) {
		t.Fatal("repeated text was copied again")
	}
	for i := range 10000 {
		o.retainTextLocked(fmt.Sprintf("new-identity-%d", i))
	}
	if len(o.retainedText.slots) != retainedTextSlots || first != source {
		t.Fatal("cache replacement changed an already retained string")
	}
	o.mu.Unlock()
}

func TestPressureDirectoryInvalidatesAndReadsCurrentValues(t *testing.T) {
	o := newTestObserver(t, Options{Mode: Metrics, MaxPressures: 2})
	row := PressureSnapshot{Component: PressureStoreQueue, InstanceID: "b", ItemsKnown: true}
	o.UpdatePressure(row)
	if page := o.FindPressures(PressureQuery{}); len(page.Pressures) != 1 {
		t.Fatal("missing first directory")
	}
	row.PendingItems = 17
	o.UpdatePressure(row)
	if page := o.FindPressures(PressureQuery{}); page.Pressures[0].PendingItems != 17 {
		t.Fatal("directory cached stale pressure values")
	}
	row.InstanceID = "a"
	o.UpdatePressure(row)
	page := o.FindPressures(PressureQuery{Limit: 1})
	if len(page.Pressures) != 1 || page.Pressures[0].InstanceID != "a" || !page.Truncated {
		t.Fatal("new identity did not invalidate sorted directory")
	}
	row.InstanceID = "c"
	o.UpdatePressure(row)
	page = o.FindPressures(PressureQuery{})
	if len(page.Pressures) != 2 || page.Pressures[0].InstanceID != "a" || page.Pressures[1].InstanceID != "c" || page.Coverage.PressureEvicted != 1 {
		t.Fatal("evicted identity remained in directory")
	}
	o.RemovePressure(PressureStoreQueue, "a")
	page = o.FindPressures(PressureQuery{})
	if len(page.Pressures) != 1 || page.Pressures[0].InstanceID != "c" {
		t.Fatal("removed identity remained in directory")
	}
}
