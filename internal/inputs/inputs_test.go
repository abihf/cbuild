package inputs

import (
	"strings"
	"testing"
)

func TestSelectedRejectsInvalidPackageSelectors(t *testing.T) {
	for _, name := range []string{"bad/name", ""} {
		_, err := Selected(Bootstrap(), nil, nil, []string{name}, "")
		if err == nil {
			t.Errorf("Selected accepted package selector %q", name)
		}
	}
}

func TestSelectedRejectsNegativeSelector(t *testing.T) {
	_, err := Selected(Bootstrap(), nil, nil, []string{"!busybox"}, "")
	if err == nil || !strings.Contains(err.Error(), "negative selector") {
		t.Fatalf("Selected error = %v, want negative-selector error", err)
	}
}
