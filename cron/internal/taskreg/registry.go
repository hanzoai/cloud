// Package taskreg shares the in-process task registry between cron and task.
// Only the cron subtree can look up callable handlers.
package taskreg

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
)

type Handler = func(context.Context, json.RawMessage) (string, error)

var (
	taskRegMu   sync.RWMutex
	nativeTasks = make(map[string]Handler)
)

// RegisterTask registers an in-process Go task executor callable from any
// cron.hanzo.ai/enabled ConfigMap via task.json. Safe for concurrent use;
// empty names and nil handlers are ignored.
func RegisterTask(name string, fn Handler) {
	name = strings.TrimSpace(name)
	if name == "" || fn == nil {
		return
	}
	taskRegMu.Lock()
	nativeTasks[name] = fn
	taskRegMu.Unlock()
}

// UnregisterTask removes a previously registered in-process task executor.
func UnregisterTask(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	taskRegMu.Lock()
	delete(nativeTasks, name)
	taskRegMu.Unlock()
}

// Lookup returns the registered in-process executor for name.
func Lookup(name string) (Handler, bool) {
	taskRegMu.RLock()
	defer taskRegMu.RUnlock()
	fn, ok := nativeTasks[name]
	return fn, ok
}

// RegisteredTasks returns the sorted names of all in-process task executors.
func RegisteredTasks() []string {
	taskRegMu.RLock()
	defer taskRegMu.RUnlock()
	out := make([]string, 0, len(nativeTasks))
	for k := range nativeTasks {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
