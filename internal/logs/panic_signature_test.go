package logs

import "testing"

func TestStableSignatureDropsPanicThreadName(t *testing.T) {
	got := StableSignatureFromTemplate("thread 'tokio-rt-worker' panicked at src/handlers.rs:<NUM>:<NUM>:")
	if got != "panicked at src/handlers.rs" {
		t.Fatalf("got %q", got)
	}
	out := "thread 'handlers::tests::repro' panicked at src/handlers.rs:21:34:\ncalled Option::unwrap() on a None value"
	if !containsFold(out, got) {
		t.Fatalf("expected %q in test panic output", got)
	}
}

func containsFold(s, sub string) bool {
	return len(sub) > 0 && (len(s) >= len(sub)) && (stringIndexFold(s, sub) >= 0)
}

func stringIndexFold(s, sub string) int {
	ls, lsub := []rune(s), []rune(sub)
	_ = ls
	_ = lsub
	for i := 0; i+len(sub) <= len(s); i++ {
		if equalFoldASCII(s[i:i+len(sub)], sub) {
			return i
		}
	}
	return -1
}

func equalFoldASCII(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca != cb {
			return false
		}
	}
	return true
}
