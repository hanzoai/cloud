package master

import (
	"testing"

	"hanzo.ai/cek"
)

func init() {
	if !testing.Testing() || cek.HasMaster() {
		return
	}
	if _, err := cek.SetDevMaster(); err != nil {
		panic("devmaster: " + err.Error())
	}
}
