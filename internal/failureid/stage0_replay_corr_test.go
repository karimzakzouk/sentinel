package failureid

import "testing"

func TestReplayTimeoutDoesNotCorrespondToTypedExceptionIncident(t *testing.T) {
	inc := FailureIdentity{
		ErrorTypes:     []string{"NoSuchElementException"},
		MessageEssence: []string{"no value present"},
		ProjectFrames:  []StackFrame{{File: "src/main/java/com/marketly/shipping/service/ShippingService.java", Line: 28}},
		HTTPStatus:     500,
		HTTPRoute:      "POST /quote",
	}
	out := "SENTINEL_REPLAY_HTTP POST /quote -> HTTP 000\n--- server log tail ---\nInitializing Spring DispatcherServlet 'dispatcherServlet'\ncurl: (28) Operation timed out after 15002 milliseconds with 0 bytes received\n"
	repro := ExtractFromOutput(out, []string{"src/main/java/com/marketly/shipping/service/ShippingService.java"})
	corr := Match(inc, repro)
	if corr.Matched {
		t.Fatalf("timeout replay with no incident exception must not correspond, got %+v", corr)
	}
}

func TestReplayHTTP500WithIncidentExceptionCorresponds(t *testing.T) {
	inc := FailureIdentity{
		ErrorTypes:     []string{"NoSuchElementException"},
		MessageEssence: []string{"no value present"},
		ProjectFrames:  []StackFrame{{File: "src/main/java/com/marketly/shipping/service/ShippingService.java", Line: 28}},
		HTTPStatus:     500,
	}
	out := "SENTINEL_REPLAY_HTTP POST /quote -> HTTP 500\njava.util.NoSuchElementException: No value present\n\tat com.marketly.shipping.service.ShippingService.calculateQuote(ShippingService.java:28)\n"
	repro := ExtractFromOutput(out, []string{"src/main/java/com/marketly/shipping/service/ShippingService.java"})
	corr := Match(inc, repro)
	if !corr.Matched {
		t.Fatalf("replay that emits the incident exception should correspond, got %+v", corr)
	}
}
