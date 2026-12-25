package cloud

import (
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"testing"
)

func TestWorkerWakeAndRelay(t *testing.T) {
	var wakes, relays int
	SetTasksWakeHandler(func(e tasksengine.Event) {
		if e.OrgID != "test" {
			t.Fatal("scope lost")
		}
		wakes++
	})
	defer SetTasksWakeHandler(nil)
	e := tasksengine.Event{Kind: "activity.scheduled", OrgID: "test"}
	withWorkerWakes(nil)(e)
	forward := withWorkerWakes(func(ev tasksengine.Event) { relays++ })
	forward(e)
	SetTasksWakeHandler(nil)
	forward(e)
	if wakes != 2 || relays != 2 {
		t.Fatalf("got %d wakes and %d relays", wakes, relays)
	}
}
