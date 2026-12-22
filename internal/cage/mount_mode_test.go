package cage

import (
	"os"
	"path/filepath"
	"testing"
)

func TestProjectMountMode(t *testing.T) {
	if got := ProjectMountMode(""); got != "auto" {
		t.Fatalf("empty profile = %q, want auto", got)
	}
	profile := t.TempDir()
	if got := ProjectMountMode(profile); got != "auto" {
		t.Fatalf("missing workbench.json = %q, want auto", got)
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{`{"project_mount_mode":"virtiofs"}`, "virtiofs"},
		{`{"project_mount_mode":"reverse-sshfs"}`, "reverse-sshfs"},
		{`{"project_mount_mode":"auto"}`, "auto"},
		{`{"project_mount_mode":"unknown"}`, "auto"},
		{`invalid-json`, "auto"},
	} {
		if err := os.WriteFile(filepath.Join(profile, "workbench.json"), []byte(tc.raw), 0600); err != nil {
			t.Fatal(err)
		}
		if got := ProjectMountMode(profile); got != tc.want {
			t.Fatalf("raw %s: got %q, want %q", tc.raw, got, tc.want)
		}
	}
}
