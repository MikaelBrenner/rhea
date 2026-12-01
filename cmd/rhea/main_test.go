package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCLIVersionAndValidate(t *testing.T) {
	if code := run([]string{"-version"}); code != 0 {
		t.Fatalf("-version exit code = %d, want 0", code)
	}

	dir := t.TempDir()
	validPath := filepath.Join(dir, "rhea.toml")
	validTOML := `
[[upstreams]]
name = "api"
target = "http://localhost:10200"
  [[upstreams.routes]]
  path = "/catalog/*"
  ttl = "60s"
`
	if err := os.WriteFile(validPath, []byte(validTOML), 0o600); err != nil {
		t.Fatal(err)
	}

	if code := run([]string{"-c", validPath, "-validate"}); code != 0 {
		t.Fatalf("-validate valid config exit code = %d, want 0", code)
	}

	invalidPath := filepath.Join(dir, "bad.toml")
	if err := os.WriteFile(invalidPath, []byte(`unknown_key = true`), 0o600); err != nil {
		t.Fatal(err)
	}
	if code := run([]string{"-config", invalidPath, "-validate"}); code != 1 {
		t.Fatalf("-validate invalid config exit code = %d, want 1", code)
	}

	if code := run([]string{"-config", filepath.Join(dir, "missing.toml"), "-validate"}); code != 1 {
		t.Fatalf("-validate missing config exit code = %d, want 1", code)
	}
}
