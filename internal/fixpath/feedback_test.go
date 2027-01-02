package fixpath

import (
	"strings"
	"testing"
)

func TestExtractSalientFailure_RealEvalOutputs(t *testing.T) {
	javaOut := strings.Repeat("[INFO] Scanning for projects...\n[INFO] Copying 1 resource\n", 15) +
		"[ERROR] COMPILATION ERROR :\n" +
		"[ERROR] /work/src/test/java/com/marketly/shipping/service/ShippingServiceIntegrationTest.java:[39,26] constructor ShippingConfig in record com.marketly.shipping.config.ShippingConfig cannot be applied to given types;\n" +
		"[ERROR] /work/src/test/java/com/marketly/shipping/service/ShippingServiceIntegrationTest.java:[39,30] cannot inherit from final com.marketly.shipping.config.ShippingConfig\n" +
		"[INFO] 2 errors\n[INFO] BUILD FAILURE\n" +
		strings.Repeat("[ERROR] To see the full stack trace of the errors, re-run Maven with the -e switch.\n[ERROR] Re-run Maven using the -X switch to enable full debug logging.\n", 15)
	gotJava := ExtractSalientFailure(javaOut, 1200)
	if !strings.Contains(gotJava, "cannot inherit from final com.marketly.shipping.config.ShippingConfig") {
		t.Fatalf("Java salient failure missed compiler error:\n%s", gotJava)
	}
	if strings.Contains(gotJava, "Re-run Maven using the -X switch") {
		t.Fatalf("Java salient failure should filter Maven boilerplate:\n%s", gotJava)
	}

	rustOut := strings.Repeat("       Fresh serde v1.0.210\n       Fresh tokio v1.40.0\n", 40) +
		"error[E0433]: failed to resolve: use of undeclared crate or module 'search_api'\n" +
		" --> tests/repro_search_query_param.rs:3:5\n" +
		"  |\n3 | use search_api::handlers;\n" +
		"error[E0599]: no method named 'oneshot' found for struct 'Router' in the current scope\n" +
		strings.Repeat("warning: unused import\n", 20)
	gotRust := ExtractSalientFailure(rustOut, 1200)
	if !strings.Contains(gotRust, "error[E0433]") || !strings.Contains(gotRust, "tests/repro_search_query_param.rs:3:5") {
		t.Fatalf("Rust salient failure missed E0433 diagnostic:\n%s", gotRust)
	}
	if strings.Contains(gotRust, "Fresh serde") {
		t.Fatalf("Rust salient failure should filter Fresh noise:\n%s", gotRust)
	}

	jestOut := "> user-api@1.0.0 test\n> jest\n\nFAIL test/repro/postgres_pool_end_reuse.test.ts\n  ● Test suite failed to run\n\n    Jest encountered an unexpected token\n    SyntaxError: Cannot use import statement outside a module\n" +
		strings.Repeat("    Out of the box Jest supports Babel, which will be used to transform your files.\n    By default \"node_modules\" folder is ignored by transformers.\n    Here's what you can do:\n     • If you are trying to use ECMAScript Modules\n", 10) +
		"Test Suites: 1 failed, 1 total\n"
	gotJest := ExtractSalientFailure(jestOut, 1200)
	if !strings.Contains(gotJest, "SyntaxError: Cannot use import statement outside a module") {
		t.Fatalf("Jest salient failure missed SyntaxError:\n%s", gotJest)
	}
	if strings.Contains(gotJest, "Out of the box Jest supports") {
		t.Fatalf("Jest salient failure should filter Jest boilerplate:\n%s", gotJest)
	}

	goOut := strings.Repeat("?   github.com/marketly-org/payments-api/pkg/foo [no test files]\n", 30) +
		"FAIL\tgithub.com/marketly-org/payments-api/internal/handler [build failed]\n" +
		"# github.com/marketly-org/payments-api/internal/handler\n" +
		"internal/handler/charge_integration_test.go:78:14: assignment mismatch: 2 variables but json.NewDecoder(resp.Body).Decode returns 1 value\nFAIL\n"
	gotGo := ExtractSalientFailure(goOut, 1200)
	if !strings.Contains(gotGo, "charge_integration_test.go:78:14: assignment mismatch") {
		t.Fatalf("Go salient failure missed file:line:col error:\n%s", gotGo)
	}
}

func TestExtractSalientFailure_PreservesRustE0603AndJestTSHint(t *testing.T) {
	rustOut := strings.Join([]string{
		"     Running /usr/local/rustup/bin/rustc --crate-name search_api " + strings.Repeat("--extern foo=/work/target/libfoo.rlib ", 60),
		"error[E0603]: struct import SearchIndex is private",
		"  --> src/search_test.rs:18:31",
		"   |",
		"18 | use crate::handlers::{search, SearchIndex};",
		"note: the struct import SearchIndex is defined here...",
		"  --> src/handlers.rs:3:5",
		"Caused by:",
		"  process didn't exit successfully: /usr/local/rustup/bin/rustc " + strings.Repeat("--extern bar=/work/target/libbar.rlib ", 60),
	}, "\n")
	got := ExtractSalientFailure(rustOut, 1200)
	if !strings.Contains(got, "error[E0603]") || !strings.Contains(got, "src/handlers.rs:3:5") {
		t.Fatalf("expected E0603 diagnostic + note location to be preserved, got:\n%s", got)
	}

	jestOut := strings.Join([]string{
		"FAIL tests/repro.test.ts",
		"  Jest encountered an unexpected token",
		"  Jest failed to parse a file.",
		"  • If you are trying to use TypeScript, see https://jestjs.io/docs/getting-started#using-typescript",
		strings.Repeat("  at stackFrame (node_modules/jest/index.js:1:1)\n", 60),
	}, "\n")
	gotJest := ExtractSalientFailure(jestOut, 1200)
	if !strings.Contains(gotJest, "trying to use TypeScript") {
		t.Fatalf("expected Jest TypeScript config hint to be preserved, got:\n%s", gotJest)
	}
}
