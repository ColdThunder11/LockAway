package types

import "testing"

func TestValidateResourceLimits(t *testing.T) {
	// Valid Process limits (only one of cpu_count, cpu_maximum, cpu_weight).
	if err := ValidateResourceLimits(IsolationProcess, 512, 0, 5000, 0, 1000, 50*1024*1024); err != nil {
		t.Fatalf("unexpected err for valid process limits: %v", err)
	}
	if err := ValidateResourceLimits(IsolationProcess, 512, 2, 0, 0, 0, 0); err != nil {
		t.Fatalf("unexpected err for process cpu_count: %v", err)
	}
	if err := ValidateResourceLimits(IsolationProcess, 512, 0, 0, 200, 0, 0); err != nil {
		t.Fatalf("unexpected err for process cpu_weight: %v", err)
	}

	// Process mutual exclusivity must be rejected.
	if err := ValidateResourceLimits(IsolationProcess, 512, 2, 5000, 0, 0, 0); err == nil {
		t.Fatal("expected error when both cpu_count and cpu_maximum are set in process isolation")
	}
	if err := ValidateResourceLimits(IsolationProcess, 512, 0, 5000, 200, 0, 0); err == nil {
		t.Fatal("expected error when both cpu_maximum and cpu_weight are set in process isolation")
	}

	// Hyper-V allows combining cpu_count + cpu_maximum + cpu_weight together.
	if err := ValidateResourceLimits(IsolationHyperV, 1024, 2, 5000, 200, 2000, 50*1024*1024); err != nil {
		t.Fatalf("unexpected err for valid hyperv combined limits: %v", err)
	}

	// Out-of-range values must fail.
	if err := ValidateResourceLimits(IsolationHyperV, -1, 0, 0, 0, 0, 0); err == nil {
		t.Fatal("expected error for negative memory")
	}
	if err := ValidateResourceLimits(IsolationHyperV, 0, 0, 10001, 0, 0, 0); err == nil {
		t.Fatal("expected error for cpu_maximum > 10000")
	}
	if err := ValidateResourceLimits(IsolationHyperV, 0, 0, 0, 10001, 0, 0); err == nil {
		t.Fatal("expected error for cpu_weight > 10000")
	}
	if err := ValidateResourceLimits(IsolationHyperV, 0, 0, 0, 0, -5, 0); err == nil {
		t.Fatal("expected error for negative storage_iops_max")
	}
	if err := ValidateResourceLimits(IsolationHyperV, 0, 0, 0, 0, 0, -5); err == nil {
		t.Fatal("expected error for negative storage_bandwidth_max")
	}
}
