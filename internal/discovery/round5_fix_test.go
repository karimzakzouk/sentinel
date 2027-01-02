package discovery

import "testing"

func TestRewriteWorkDirRefs_LeavesRelativeAppPathsAlone(t *testing.T) {
	cases := map[string]string{
		"./app/sidekiq_init.rb":            "./app/sidekiq_init.rb",
		"/app/shipping-api.jar":            "./shipping-api.jar",
		"exec java -jar /app/x.jar":        "exec java -jar ./x.jar",
		"app/server.js":                    "app/server.js",
	}
	for in, want := range cases {
		if got := rewriteWorkDirRefs(in, "/app/"); got != want {
			t.Errorf("rewriteWorkDirRefs(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFilterTestFilePaths_DropsProductionSources(t *testing.T) {
	got := filterTestFilePaths([]string{"src/main.rs", "tests/test_checkout.py", "internal/handler/charge_test.go", "spec/lock/distributed_lock_spec.rb"})
	if len(got) != 3 {
		t.Fatalf("expected 3 test files, got %v", got)
	}
	for _, g := range got {
		if g == "src/main.rs" {
			t.Fatalf("production source src/main.rs must not be frozen as a test file")
		}
	}
}
