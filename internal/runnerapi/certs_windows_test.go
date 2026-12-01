package runnerapi

import "testing"

func TestGenerateRefusedOnWindows(t *testing.T) {
	if _, err := Generate(CertOptions{}); err == nil {
		t.Fatal("Generate succeeded on Windows")
	}
}
