package fsutil

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteModeAndReplacement(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		write    func(t *testing.T, path string, data []byte) error
		wantMode os.FileMode
	}{
		{
			name: "write keeps restrictive 0600",
			write: func(t *testing.T, path string, data []byte) error {
				t.Helper()
				return Write(path, data)
			},
			wantMode: 0o600,
		},
		{
			name: "write mode applies requested mode",
			write: func(t *testing.T, path string, data []byte) error {
				t.Helper()
				return WriteMode(path, data, 0o644)
			},
			wantMode: 0o644,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// A restrictive umask must not weaken or alter the requested mode.
			old := setUmask(0o077)
			defer setUmask(old)
			path := filepath.Join(dir, "target")
			if err := tt.write(t, path, []byte("first")); err != nil {
				t.Fatalf("write: %v", err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tt.wantMode {
				t.Errorf("mode = %o, want %o", got, tt.wantMode)
			}
			if string(readFile(t, path)) != "first" {
				t.Error("wrong content")
			}
			// Replace an existing file, including one with different content
			// and a different mode.
			if chmodErr := os.Chmod(path, 0o400); chmodErr != nil {
				t.Fatal(chmodErr)
			}
			if writeErr := tt.write(t, path, []byte("second")); writeErr != nil {
				t.Fatalf("replace: %v", err)
			}
			if string(readFile(t, path)) != "second" {
				t.Error("wrong replaced content")
			}
			info, err = os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			if got := info.Mode().Perm(); got != tt.wantMode {
				t.Errorf("replaced mode = %o, want %o", got, tt.wantMode)
			}
		})
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	got, err := os.ReadFile(path) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestWriteModeNoLeftoverTempFile(t *testing.T) {
	t.Parallel()
	leftovers := func(t *testing.T, dir string) []string {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), ".azath-") && strings.HasSuffix(entry.Name(), ".tmp") {
				names = append(names, entry.Name())
			}
		}
		return names
	}
	t.Run("success leaves no temp file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := WriteMode(filepath.Join(dir, "target"), []byte("data"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		if got := leftovers(t, dir); len(got) != 0 {
			t.Errorf("leftover temp files: %v", got)
		}
	})
	t.Run("failure leaves no temp file", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		if err := WriteMode(filepath.Join(dir, "subdir", "target"), []byte("data"), 0o644); err == nil {
			t.Fatal("write to missing parent directory succeeded")
		}
		if got := leftovers(t, dir); len(got) != 0 {
			t.Errorf("leftover temp files: %v", got)
		}
	})
}

func TestWriteModeMissingParentDirectory(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	err := WriteMode(filepath.Join(dir, "missing", "target"), []byte("data"), 0o644)
	if err == nil {
		t.Fatal("write to missing parent directory succeeded")
	}
	if _, statErr := os.Stat(filepath.Join(dir, "missing")); statErr == nil {
		t.Error("parent directory was created")
	}
}
