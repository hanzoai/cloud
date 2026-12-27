package script

import (
	"encoding/json"
	"errors"
	"fmt"
)

// Describe is retained for the offline cmd/piece CLI signature. In-process JS
// execution has been removed; piece catalog metadata is maintained offline.
func Describe(bundledJS []byte) (json.RawMessage, error) {
	rt, err := NewRuntime(nil)
	if err != nil {
		return nil, err
	}
	if _, err := rt.Compile("piece", bundledJS); err != nil {
		return nil, fmt.Errorf("script: describe: %w", err)
	}
	return nil, errors.New("script: JS introspection removed (use offline generator)")
}

// Loads reports whether a program bundle is syntactically valid CommonJS.
func Loads(name string, bundledJS []byte) error {
	rt, err := NewRuntime(nil)
	if err != nil {
		return err
	}
	_, err = rt.Compile(name, bundledJS)
	return err
}
