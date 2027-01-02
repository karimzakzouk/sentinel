package fixpath

import "testing"

func TestDetectSkippedTestOutput(t *testing.T) {
	cases := []struct {
		out  string
		want bool
	}{
		{"=== RUN   TestPay\n--- SKIP: TestPay (0.00s)\nPASS\n", true},
		{"===== 1 skipped, 4 passed in 0.42s =====", true},
		{"Tests run: 5, Failures: 0, Errors: 0, Skipped: 1", true},
		{"test result: ok. 3 passed; 0 failed; 1 ignored; 0 measured", true},
		{"5 examples, 0 failures, 1 pending", true},
		{"Tests run: 5, Failures: 1, Errors: 0, Skipped: 0", false},
		{"test result: FAILED. 3 passed; 1 failed; 0 ignored", false},
		{"FAIL: TestPay (0.01s)\nexpected 200 got 500", false},
	}
	for _, tc := range cases {
		got, _ := detectSkippedTestOutput(tc.out)
		if got != tc.want {
			t.Fatalf("detectSkippedTestOutput(%q) = %v, want %v", tc.out, got, tc.want)
		}
	}
}
