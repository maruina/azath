package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kms "github.com/siderolabs/kms-client/api/kms"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

func TestParseMountedShares(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name  string
		input string
		want  []string
	}{
		{
			name:  "single volume",
			input: "36 35 98:0 / /volume1/homes rw,noatime shared:1 - ext4 /dev/root rw\n",
			want:  []string{"homes"},
		},
		{
			name: "multiple volumes",
			input: "36 35 98:0 / /volume1/homes rw - ext4 /dev/root rw\n" +
				"37 35 98:0 / /volume12/media rw - ext4 /dev/root rw\n",
			want: []string{"homes", "media"},
		},
		{
			name: "decoded escapes",
			input: "36 35 98:0 / /volume1/my\\040share rw - ext4 /dev/root rw\n" +
				"37 35 98:0 / /volume1/tab\\011share rw - ext4 /dev/root rw\n" +
				"38 35 98:0 / /volume1/back\\134slash rw - ext4 /dev/root rw\n",
			want: []string{"my share", "tab\tshare", "back\\slash"},
		},
		{
			name: "ignored path shapes",
			input: "1 1 1:1 / /volume/homes rw - ext4 /dev/root rw\n" +
				"2 1 1:1 / /volume1/homes/extra rw - ext4 /dev/root rw\n" +
				"3 1 1:1 / /opt/homes rw - ext4 /dev/root rw\n" +
				"4 1 1:1 / /volume1 rw - ext4 /dev/root rw\n" +
				"5 1 1:1 / /volume1/ rw - ext4 /dev/root rw\n" +
				"6 1 1:1 / /volumeX/homes rw - ext4 /dev/root rw\n",
			want: nil,
		},
		{
			name:  "source field ignored",
			input: "36 35 98:0 / / rw shared:1 - ext4 /volume1/homes rw\n",
			want:  nil,
		},
		{
			name: "short and malformed lines ignored",
			input: "36 35 98:0 /volume1/homes\n" +
				"37 35 98:0 / / - ext4 /dev/root rw\n" +
				"\n" +
				"38 35 98:0 / /volume1/homes rw - ext4 /dev/root rw\n",
			want: []string{"homes"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := parseMountedShares([]byte(tt.input))
			want := make(map[string]struct{}, len(tt.want))
			for _, name := range tt.want {
				want[name] = struct{}{}
			}
			if !maps.Equal(got, want) {
				t.Fatalf("parseMountedShares() = %v, want %v", got, want)
			}
		})
	}
}

func TestReadMountedSharesFromErrors(t *testing.T) {
	t.Parallel()
	if _, err := readMountedSharesFrom(filepath.Join(t.TempDir(), "missing")); err == nil {
		t.Fatal("missing mount table succeeded")
	}
	large := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(large, bytes.Repeat([]byte("a"), maxMountInfoSize+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readMountedSharesFrom(large); err == nil {
		t.Fatal("oversized mount table succeeded")
	}
}

type countingUnsealer struct {
	kms.UnimplementedKMSServiceServer
	plaintext []byte
	calls     atomic.Int64
}

func (c *countingUnsealer) Seal(context.Context, *kms.Request) (*kms.Response, error) {
	return nil, status.Error(codes.Unimplemented, "seal not implemented")
}

func (c *countingUnsealer) Unseal(context.Context, *kms.Request) (*kms.Response, error) {
	c.calls.Add(1)
	return &kms.Response{Data: append([]byte(nil), c.plaintext...)}, nil
}

func startCountingUnsealer(t *testing.T, plaintext []byte) (string, *countingUnsealer, func()) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("creating listener: %v", err)
	}
	srv := grpc.NewServer()
	fake := &countingUnsealer{plaintext: plaintext}
	kms.RegisterKMSServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	return lis.Addr().String(), fake, func() { srv.Stop() }
}

func writeSynologyShares(t *testing.T, cfg string, names ...string) {
	t.Helper()
	blob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- test-owned config
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("shares:\n")
	for _, name := range names {
		fmt.Fprintf(&b, "  - {name: %q, sealed_blob: %q}\n", name, blob)
	}
	_, err = f.WriteString(b.String())
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSynologySkipsMountedShares(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media")

	var mounted []string
	snapshots := 0
	deps := synologyDeps{
		now:   time.Now,
		sleep: sleepContext,
		mount: func(_ context.Context, name string, _ []byte) error {
			mounted = append(mounted, name)
			return nil
		},
		mountState: func() (map[string]struct{}, error) {
			snapshots++
			return map[string]struct{}{"homes": {}}, nil
		},
	}
	var output bytes.Buffer
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if fake.calls.Load() != 1 {
		t.Errorf("unseal calls = %d, want 1", fake.calls.Load())
	}
	if strings.Join(mounted, ",") != "media" {
		t.Errorf("mounts = %v, want [media]", mounted)
	}
	if snapshots != 1 {
		t.Errorf("mount-state snapshots = %d, want 1", snapshots)
	}
	if output.String() != "homes: mounted\nmedia: mounted\n" {
		t.Errorf("output = %q", output.String())
	}
}

func TestSynologyAllSharesMountedExitsZero(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media")

	mounts := 0
	deps := synologyDeps{
		now:   time.Now,
		sleep: sleepContext,
		mount: func(context.Context, string, []byte) error { mounts++; return nil },
		mountState: func() (map[string]struct{}, error) {
			return map[string]struct{}{"homes": {}, "media": {}}, nil
		},
	}
	var output bytes.Buffer
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if fake.calls.Load() != 0 || mounts != 0 {
		t.Errorf("calls = %d, mounts = %d, want 0 and 0", fake.calls.Load(), mounts)
	}
	if output.String() != "homes: mounted\nmedia: mounted\n" {
		t.Errorf("output = %q", output.String())
	}
}

func TestSynologyMountedShareSkipsInvalidBlob(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- test-owned config
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("shares:\n  - {name: homes, sealed_blob: /nonexistent/blob}\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	mounts := 0
	deps := synologyDeps{
		now:        time.Now,
		sleep:      sleepContext,
		mount:      func(context.Context, string, []byte) error { mounts++; return nil },
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{"homes": {}}, nil },
	}
	var output bytes.Buffer
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SetOut(&output)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if fake.calls.Load() != 0 || mounts != 0 {
		t.Errorf("calls = %d, mounts = %d, want 0 and 0", fake.calls.Load(), mounts)
	}
	if output.String() != "homes: mounted\n" {
		t.Errorf("output = %q", output.String())
	}
}

func TestSynologyMountStateErrorFailsClosed(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media")

	mounts := 0
	deps := synologyDeps{
		now:   time.Now,
		sleep: sleepContext,
		mount: func(context.Context, string, []byte) error { mounts++; return nil },
		mountState: func() (map[string]struct{}, error) {
			return nil, errors.New("cannot open input file")
		},
	}
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.HasPrefix(err.Error(), "reading mount table:") {
		t.Fatalf("err = %v, want reading mount table prefix", err)
	}
	if fake.calls.Load() != 0 || mounts != 0 {
		t.Errorf("calls = %d, mounts = %d, want 0 and 0", fake.calls.Load(), mounts)
	}
}

func TestSynologyMountedSkipJSONDocument(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media", "backup")

	mounts := 0
	deps := synologyDeps{
		now:   time.Now,
		sleep: sleepContext,
		mount: func(context.Context, string, []byte) error { mounts++; return nil },
		mountState: func() (map[string]struct{}, error) {
			return map[string]struct{}{"homes": {}}, nil
		},
	}
	var stdout, stderr bytes.Buffer
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--json"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	var decoded struct {
		Success bool `json:"success"`
		Shares  []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"shares"`
	}
	dec := json.NewDecoder(&stdout)
	if err := dec.Decode(&decoded); err != nil {
		t.Fatalf("decoding json: %v", err)
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		t.Fatalf("output has trailing content: %v", err)
	}
	if !decoded.Success {
		t.Error("success = false, want true")
	}
	var names, statuses []string
	for _, share := range decoded.Shares {
		names = append(names, share.Name)
		statuses = append(statuses, share.Status)
	}
	if strings.Join(names, ",") != "homes,media,backup" {
		t.Errorf("names = %v", names)
	}
	if strings.Join(statuses, ",") != "mounted,mounted,mounted" {
		t.Errorf("statuses = %v", statuses)
	}
	if fake.calls.Load() != 2 || mounts != 2 {
		t.Errorf("calls = %d, mounts = %d, want 2 and 2", fake.calls.Load(), mounts)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty", stderr.String())
	}
}
