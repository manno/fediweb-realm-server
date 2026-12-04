package nickname

import "testing"

// Expected values come from the viewer's JS nickname(), title-cased.
func TestMatchesViewer(t *testing.T) {
	for in, want := range map[string]string{
		"http://localhost:8080/visitors/anon-1":                                    "Fern Otter",
		"https://realm.example/visitors/anon-0f6c2a51-7d3e-4b1a-9c55-2e8f0d4b7a10": "Willow Fox",
		"x":    "Zesty Otter",
		"äöü🦊": "Nimble Fox",
	} {
		if got := Of(in); got != want {
			t.Errorf("Of(%q) = %q, want %q", in, got, want)
		}
	}
}
