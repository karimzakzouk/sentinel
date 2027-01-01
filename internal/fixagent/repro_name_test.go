package fixagent

import "testing"

func TestConformReproTestName(t *testing.T) {
	goTests := map[string]bool{"pricing/order_test.go": true}
	if got := conformReproTestName("pricing/order_test_lowercase_region.go", goTests); got != "pricing/order_test_lowercase_region_test.go" {
		t.Fatalf("go convention: got %s", got)
	}
	if got := conformReproTestName("pricing/order_lowercase_region_test.go", goTests); got != "pricing/order_lowercase_region_test.go" {
		t.Fatalf("already conforming changed: %s", got)
	}
	pyTests := map[string]bool{"tests/test_allocator.py": true}
	if got := conformReproTestName("tests/allocator_repro.py", pyTests); got != "tests/test_allocator_repro.py" {
		t.Fatalf("py convention: got %s", got)
	}
	jsTests := map[string]bool{"test/gateway.test.mjs": true}
	if got := conformReproTestName("test/gateway_repro.mjs", jsTests); got != "test/gateway_repro.test.mjs" {
		t.Fatalf("node convention: got %s", got)
	}
	if got := conformReproTestName("x/y.go", nil); got != "x/y.go" {
		t.Fatalf("no frozen tests should leave path unchanged: %s", got)
	}
}
