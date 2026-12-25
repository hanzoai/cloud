package cloud

import (
	tasksengine "hanzo.ai/tasks/pkg/tasks"
	"sync/atomic"
)

// The engine already fans out local events through Relay and remote events
// through Hear. Observe those same deliveries, without a second broker reader.
var tasksObserver atomic.Pointer[func(tasksengine.Event)]

// SetTasksWakeHandler installs the workflow plugin's in-process notification
// handler. It must not retain the event, block the engine, or publish it back.
func SetTasksWakeHandler(f func(tasksengine.Event)) {
	if f == nil {
		tasksObserver.Store(nil)
		return
	}
	tasksObserver.Store(&f)
}

func tasksWake(ev tasksengine.Event) {
	if fn := tasksObserver.Load(); fn != nil {
		(*fn)(ev)
	}
}

func withWorkerWakes(relay func(tasksengine.Event)) func(tasksengine.Event) {
	return func(ev tasksengine.Event) {
		tasksWake(ev)
		if relay != nil {
			relay(ev)
		}
	}
}
