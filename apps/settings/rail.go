package settings

// rail.go validates the app_rail setting (HIP-1418): a person's ordered list
// of first-party application ids in the shared app rail.
//
// Every other config key stays opaque. app_rail is checked because it names
// applications from the canonical first-party directory (GET /v1/catalog/apps):
// it must be an array of distinct directory ids, no longer than the directory,
// or null to clear it. Saving a rail grants nothing: admission, entitlement,
// beta access and native installation stay with their own authorities.

import (
	"fmt"
	"sync"

	"hanzo.ai/cloud/apps/catalog"
	"zap-proto.io/zip"
)

// railKey is the config key HIP-1418 names.
const railKey = "app_rail"

var (
	railOnce sync.Once
	railIDs  map[string]bool
	railErr  error
)

func directoryIDs() (map[string]bool, error) {
	railOnce.Do(func() {
		ids, err := catalog.DirectoryAppIDs()
		if err != nil {
			railErr = err
			return
		}
		railIDs = make(map[string]bool, len(ids))
		for _, id := range ids {
			railIDs[id] = true
		}
	})
	return railIDs, railErr
}

// validateRail checks a settings config's app_rail value, when the config carries one.
func validateRail(config map[string]any) error {
	v, ok := config[railKey]
	if !ok || v == nil {
		return nil // absent, or null: clears the key
	}
	known, err := directoryIDs()
	if err != nil {
		return zip.Errorf(500, "validate %s: the application directory is unavailable: %v", railKey, err)
	}
	list, ok := v.([]any)
	if !ok {
		return zip.ErrBadRequest(railKey + " must be an array of application ids, or null to clear it")
	}
	if len(list) > len(known) {
		return zip.ErrBadRequest(fmt.Sprintf("%s lists more than the %d applications in the directory", railKey, len(known)))
	}
	seen := make(map[string]bool, len(list))
	for i, e := range list {
		id, ok := e.(string)
		if !ok {
			return zip.ErrBadRequest(fmt.Sprintf("%s[%d] must be an application id string", railKey, i))
		}
		if !known[id] {
			return zip.ErrBadRequest(fmt.Sprintf("%s[%d]: %q is not an application in the directory", railKey, i, id))
		}
		if seen[id] {
			return zip.ErrBadRequest(fmt.Sprintf("%s lists %q twice", railKey, id))
		}
		seen[id] = true
	}
	return nil
}
