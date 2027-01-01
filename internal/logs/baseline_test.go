package logs_test

import (
	"testing"

	"github.com/karimzakzouk/sentinel/internal/logs"
)

func TestBaselineTracker_DetectsNewAndSpikingTemplatesWithoutEnglishRegex(t *testing.T) {
	d := logs.NewDrain(4, 0.5)
	bt := logs.NewBaselineTracker(3)

	// Feed 3 healthy warmup windows with normal French/neutral traffic logs.
	for i := 0; i < 3; i++ {
		t1 := d.Add("2027-01-01T12:00:01Z requete traitee avec succes pour utilisateur 101")
		t2 := d.Add("2027-01-01T12:00:02Z verification sante ok latence 12ms")
		anoms, warmed := bt.ObserveWindow("prod/checkout", false, []logs.TemplateObservation{
			{ID: t1.ID, Template: t1.Template, Count: 5, Sample: "requete traitee"},
			{ID: t2.ID, Template: t2.Template, Count: 2, Sample: "verification sante ok"},
		})
		if warmed || len(anoms) != 0 {
			t.Fatalf("warmup scan %d should not alert: warmed=%v anoms=%+v", i, warmed, anoms)
		}
	}

	// Window 4: brand-new French error template (contains zero English error keywords!)
	tNew := d.Add("2027-01-01T12:05:00Z echec critique connexion base donnees refusee port 5432")
	anoms, warmed := bt.ObserveWindow("prod/checkout", true, []logs.TemplateObservation{
		{ID: tNew.ID, Template: tNew.Template, Count: 1, Sample: "echec critique connexion base donnees refusee port 5432"},
	})
	if !warmed || len(anoms) != 1 || anoms[0].Reason != "new_template" {
		t.Fatalf("expected new_template anomaly for non-English log, got warmed=%v anoms=%+v", warmed, anoms)
	}

	// Derive stable Judge signature directly from the learned Drain template.
	sig := logs.StableSignatureFromTemplate(anoms[0].Template)
	if sig != "echec critique connexion base donnees refusee port" {
		t.Fatalf("unexpected stable signature: %q", sig)
	}

	// Window 5: existing template spikes 5x above baseline max (5 -> 25).
	t1 := d.Add("2027-01-01T12:06:01Z requete traitee avec succes pour utilisateur 999")
	spikeAnoms, _ := bt.ObserveWindow("prod/checkout", false, []logs.TemplateObservation{
		{ID: t1.ID, Template: t1.Template, Count: 25, Sample: "requete traitee"},
	})
	if len(spikeAnoms) != 1 || spikeAnoms[0].Reason != "spike" {
		t.Fatalf("expected spike anomaly, got %+v", spikeAnoms)
	}
}

func TestExtractSignatureFromLogs_LanguageAgnostic(t *testing.T) {
	sig := logs.ExtractSignatureFromLogs("2027-01-01T12:00:00Z [web] panic: runtime error: index out of range [3] with length 2\n")
	if sig == "" || sig != "panic: runtime error: index out of range" {
		t.Fatalf("unexpected signature: %q", sig)
	}
}

func TestStableSignatureFromTemplate_StructuredErrorAndMetaStripping(t *testing.T) {
	sig1 := logs.StableSignatureFromTemplate("2027-01-01 17:02:38 [error] checkout failed customer=test@example.com error=timed out")
	if sig1 != "timed out" {
		t.Fatalf("expected structured error value 'timed out', got %q", sig1)
	}
	sig2 := logs.StableSignatureFromTemplate("[2027-01-01 17:02:34,246: ERROR/ForkPoolWorker-4] send_email.failed id=notif-inj-<*> err=gaierror: [Errno -2] Name or service not known")
	if sig2 != "gaierror: [Errno -2] Name or service not known" {
		t.Fatalf("expected gaierror diagnostic, got %q", sig2)
	}
}
