func TestVisorEnforcement(t *testing.T) {
	// Test syscall policy enforcement
	if err := visor.TestSyscallPolicy("deny execve", "test_process", "execve", "denied"); err != nil {
		t.Fatalf("Syscall policy test failed: %v", err)
	}

	// Test network policy enforcement
	if err := visor.TestNetworkPolicy("deny tcp 80", "test_connection", "tcp", 80, "denied"); err != nil {
		t.Fatalf("Network policy test failed: %v", err)
	}

	// Test process isolation
	if err := visor.TestProcessIsolation("test_container", "isolated", "successfully isolated"); err != nil {
		t.Fatalf("Process isolation test failed: %v", err)
	}

	// Test audit stream
	auditEvents, err := visor.CollectAuditEvents("test_process")
	if err != nil {
		t.Fatalf("Audit collection failed: %v", err)
	}
	if len(auditEvents) == 0 {
		t.Fatal("No audit events collected")
	}
}