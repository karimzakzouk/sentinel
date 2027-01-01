package discovery

import (
	"reflect"
	"testing"
)

func TestObservableTestCommandAddsJSONOnlyToPlainGoTest(t *testing.T) {
	cases := []struct {
		in, want []string
	}{
		{[]string{"go", "test", "./checkout"}, []string{"go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "./checkout/..."}, []string{"go", "test", "-json", "./checkout/..."}},
		{[]string{"/usr/local/go/bin/go", "test", "./checkout"}, []string{"/usr/local/go/bin/go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "-v", "./checkout"}, []string{"go", "test", "-v", "./checkout"}},
		{[]string{"go", "test", "-json", "./checkout"}, []string{"go", "test", "-json", "./checkout"}},
		{[]string{"go", "test", "./checkout", "--", "-v"}, []string{"go", "test", "-json", "./checkout", "--", "-v"}},
		{[]string{"pytest", "-q"}, []string{"pytest", "-q"}},
		{[]string{"make", "test"}, []string{"make", "test"}},
		{[]string{"go", "vet", "./checkout"}, []string{"go", "vet", "./checkout"}},
	}
	for _, c := range cases {
		if got := ObservableTestCommand(c.in); !reflect.DeepEqual(got, c.want) {
			t.Errorf("ObservableTestCommand(%v) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseTestCountReadsGoTestJSON(t *testing.T) {
	out := `{"Action":"start","Package":"x/checkout"}
{"Action":"run","Package":"x/checkout","Test":"TestApply"}
{"Action":"pass","Package":"x/checkout","Test":"TestApply"}
{"Action":"run","Package":"x/checkout","Test":"TestOther"}
{"Action":"fail","Package":"x/checkout","Test":"TestOther"}
{"Action":"skip","Package":"x/checkout","Test":"TestSkipped"}
{"Action":"fail","Package":"x/checkout"}
`
	n, ok := ParseTestCount(out)
	if !ok || n != 2 {
		t.Fatalf("ParseTestCount(json) = %d, %v; want 2, true", n, ok)
	}
	if _, ok := ParseTestCount("ok  \tx/checkout\t0.003s\n"); ok {
		t.Fatalf("non-verbose go test output must not be counted as parseable")
	}
}
