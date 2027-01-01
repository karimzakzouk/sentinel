package judge

import "testing"

func TestSignatureMatchesOutput(t *testing.T) {
	sig := "ERROR: panic in checkout.ApplyDiscount: runtime error: invalid memory address or nil pointer dereference"
	jsonOut := `{"Action":"output","Package":"example.com/fixture/checkout","Test":"TestApplyDiscount_UnknownCoupon","Output":"panic: runtime error: invalid memory address or nil pointer dereference [recovered, repanicked]\n"}`
	cases := []struct {
		name, out, sig string
		want           bool
	}{
		{"exact log line", "2027/01/01 " + sig, sig, true},
		{"go test panic without log prefix", jsonOut, sig, true},
		{"different failure", "--- FAIL: TestX\n    x_test.go:9: want 200, got 500\n", sig, false},
		{"short generic suffix only", "panic: runtime error: index out of range", "ERROR: handler failed: runtime error: nil", false},
		{"empty signature", "anything", "", true},
		{"structured error= field without customer id", "httpx.ReadTimeout: timed out", "checkout failed customer=test@example.com error=timed out", true},
		{"structured err= gaierror without job id", "socket.gaierror: [Errno -2] Name or service not known", "send_email.failed id=notif-inj-1 err=gaierror: [Errno -2] Name or service not known", true},
		{"structured error= unrelated failure still rejected", "AssertionError: expected 200 got 400", "checkout failed customer=test@example.com error=timed out", false},
	}
	for _, c := range cases {
		if got := SignatureMatchesOutput(c.out, c.sig); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}
