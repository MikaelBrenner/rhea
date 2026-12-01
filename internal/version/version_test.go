package version

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	got := String()
	if !strings.Contains(got, "rhea ") || !strings.Contains(got, Version) {
		t.Fatalf("unexpected version string: %q", got)
	}
}
