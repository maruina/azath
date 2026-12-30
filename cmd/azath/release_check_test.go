package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func writeTarGz(t *testing.T, path string, entries []string) {
	t.Helper()
	f, err := os.Create(path) // #nosec G304 -- path is inside t.TempDir()
	if err != nil {
		t.Fatalf("create %s: %v", path, err)
	}
	gw := gzip.NewWriter(f)
	tw := tar.NewWriter(gw)
	// Use incompressible random bytes so gzip flushes earlier tar headers before
	// the end of the archive; truncating the tail still emits both filenames.
	body := make([]byte, 32<<10)
	if _, err := rand.Read(body); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	for _, name := range entries {
		hdr := &tar.Header{Name: name, Mode: 0o644, Size: int64(len(body))}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header %s: %v", name, err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body %s: %v", name, err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gw.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("close file: %v", err)
	}
}

func truncateKeepingBothNames(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	const trimBytes = 100
	if info.Size() <= trimBytes {
		t.Fatalf("file %s too small (%d bytes)", path, info.Size())
	}
	if err = os.Truncate(path, info.Size()-trimBytes); err != nil {
		t.Fatalf("truncate %s: %v", path, err)
	}
	out, err := exec.CommandContext(t.Context(), "tar", "-tzf", path).Output() // #nosec G204 -- path is inside t.TempDir()
	if err == nil {
		t.Fatalf("expected truncated archive %s to fail tar -tzf", path)
	}
	if !bytes.Contains(out, []byte("azath\n")) || !bytes.Contains(out, []byte("deploy/systemd/azath.service\n")) {
		t.Fatalf("expected tar -tzf to emit both filenames before failing, got %q", out)
	}
}

func TestVerifyReleaseAssets(t *testing.T) {
	t.Parallel()

	scriptPath := filepath.Join("..", "..", "deploy", "scripts", "verify_release_assets.sh")
	validEntries := []string{"azath", "deploy/systemd/azath.service"}
	validChecksums := "deadbeef  azath_linux_amd64.tar.gz\nfeedface  azath_linux_arm64.tar.gz\n"

	cases := []struct {
		name          string
		amd64         []string // nil omits the archive
		arm64         []string // nil omits the archive
		truncateAMD64 bool
		truncateARM64 bool
		checksums     string
		wantErr       bool
	}{
		{
			name:      "both archives and checksums valid",
			amd64:     validEntries,
			arm64:     validEntries,
			checksums: validChecksums,
		},
		{
			name:      "invalid first archive fails even when second archive is valid",
			amd64:     []string{"azath", "deploy/systemd/azath.service", "extra.txt"},
			arm64:     validEntries,
			checksums: validChecksums,
			wantErr:   true,
		},
		{
			name:      "missing first archive fails even when second archive is valid",
			arm64:     validEntries,
			checksums: validChecksums,
			wantErr:   true,
		},
		{
			name:          "truncated first archive fails even when listing emits expected names",
			amd64:         validEntries,
			arm64:         validEntries,
			truncateAMD64: true,
			checksums:     validChecksums,
			wantErr:       true,
		},
		{
			name:          "truncated second archive fails even when listing emits expected names",
			amd64:         validEntries,
			arm64:         validEntries,
			truncateARM64: true,
			checksums:     validChecksums,
			wantErr:       true,
		},
		{
			name:      "wrong checksums file fails",
			amd64:     validEntries,
			arm64:     validEntries,
			checksums: "deadbeef  azath_linux_amd64.tar.gz\n",
			wantErr:   true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dist := t.TempDir()
			amd64Path := filepath.Join(dist, "azath_linux_amd64.tar.gz")
			arm64Path := filepath.Join(dist, "azath_linux_arm64.tar.gz")
			if tc.amd64 != nil {
				writeTarGz(t, amd64Path, tc.amd64)
			}
			if tc.arm64 != nil {
				writeTarGz(t, arm64Path, tc.arm64)
			}
			if tc.truncateAMD64 {
				truncateKeepingBothNames(t, amd64Path)
			}
			if tc.truncateARM64 {
				truncateKeepingBothNames(t, arm64Path)
			}
			if err := os.WriteFile(filepath.Join(dist, "checksums.txt"), []byte(tc.checksums), 0o600); err != nil {
				t.Fatalf("write checksums: %v", err)
			}

			cmd := exec.CommandContext(t.Context(), "sh", scriptPath, dist) // #nosec G204 -- fixed repo script and t.TempDir()
			out, err := cmd.CombinedOutput()
			if tc.wantErr && err == nil {
				t.Fatalf("expected error, got exit 0 (output: %s)", out)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("expected exit 0, got %v (output: %s)", err, out)
			}
		})
	}
}
