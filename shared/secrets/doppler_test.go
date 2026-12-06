package secrets

import "testing"

func TestDopplerProvider(t *testing.T) {
	mgr := newTestManager(t, "doppler-off")

	if mgr.IsDopplerEnabled() {
		t.Fatal("IsDopplerEnabled without providers = true")
	}

	if provider, ok := mgr.GetDopplerProvider(); ok || provider != nil {
		t.Fatalf("GetDopplerProvider without providers = %v, %v", provider, ok)
	}

	other := newTestManager(t, "doppler-other", WithProvider("vault", newFakeProvider(nil)))
	if other.IsDopplerEnabled() {
		t.Fatal("IsDopplerEnabled with a non-doppler provider = true")
	}

	doppler := newFakeProvider(nil)
	enabled := newTestManager(t, "doppler-on", WithProvider(dopplerProviderName, doppler))

	if !enabled.IsDopplerEnabled() {
		t.Fatal("IsDopplerEnabled with doppler registered = false")
	}

	provider, ok := enabled.GetDopplerProvider()
	if !ok || provider != doppler {
		t.Fatalf("GetDopplerProvider = %v, %v", provider, ok)
	}
}
