package trust

import "testing"

func TestEmbeddedInventoryPassesNativeValidator(t *testing.T) {
	if len(baseInventory.controls) == 0 {
		t.Fatal("expected non-empty controls inventory")
	}
	if len(baseInventory.frameworkIDs) == 0 {
		t.Fatal("expected non-empty frameworks inventory")
	}
	for _, c := range baseInventory.controls {
		id, _ := c["id"].(string)
		if errs := validateRecord("control", id, c, baseInventory.clauseIndex); len(errs) > 0 {
			t.Errorf("control %s failed validation: %v", id, errs)
		}
	}
	for _, sp := range baseInventory.subprocessors {
		id, _ := sp["id"].(string)
		if errs := validateRecord("subprocessor", id, sp, baseInventory.clauseIndex); len(errs) > 0 {
			t.Errorf("subprocessor %s failed validation: %v", id, errs)
		}
	}
}
