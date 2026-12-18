package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	kms "github.com/siderolabs/kms-client/api/kms"
	"github.com/spf13/cobra"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

var retryStart = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

type fakeSynologyTimer struct {
	now    time.Time
	sleeps []time.Duration
}

func (f *fakeSynologyTimer) Now() time.Time { return f.now }

func (f *fakeSynologyTimer) Sleep(ctx context.Context, delay time.Duration) error {
	f.sleeps = append(f.sleeps, delay)
	f.now = f.now.Add(delay)
	return ctx.Err()
}

type scriptedUnsealer struct {
	kms.UnimplementedKMSServiceServer
	calls   atomic.Int64
	respond func(call int64) ([]byte, error)
}

func (u *scriptedUnsealer) Seal(context.Context, *kms.Request) (*kms.Response, error) {
	return nil, status.Error(codes.Unimplemented, "seal not implemented")
}

func (u *scriptedUnsealer) Unseal(context.Context, *kms.Request) (*kms.Response, error) {
	data, err := u.respond(u.calls.Add(1))
	if err != nil {
		return nil, err
	}
	return &kms.Response{Data: append([]byte(nil), data...)}, nil
}

func startScriptedUnsealer(t *testing.T, respond func(call int64) ([]byte, error)) (string, *scriptedUnsealer, func()) {
	t.Helper()
	lis, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("creating listener: %v", err)
	}
	srv := grpc.NewServer()
	fake := &scriptedUnsealer{respond: respond}
	kms.RegisterKMSServiceServer(srv, fake)
	go func() { _ = srv.Serve(lis) }()
	return lis.Addr().String(), fake, func() { srv.Stop() }
}

func newQuietSynologyCmd(deps synologyDeps) *cobra.Command {
	cmd := newSynologyCmdWithDeps(deps)
	cmd.SilenceErrors = true
	cmd.SilenceUsage = true
	return cmd
}

func writeSynologyShareEntries(t *testing.T, cfg string, shares ...string) {
	t.Helper()
	f, err := os.OpenFile(cfg, os.O_APPEND|os.O_WRONLY, 0) // #nosec G304 -- test-owned config
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("shares:\n")
	for _, share := range shares {
		b.WriteString("  - " + share + "\n")
	}
	_, err = f.WriteString(b.String())
	_ = f.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestSynologyRetryBackoffSchedule(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("private-passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes")

	timer := &fakeSynologyTimer{now: retryStart}
	mounts := 0
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(ctx context.Context, _ string, secret []byte) error {
			mounts++
			if _, ok := ctx.Deadline(); !ok {
				t.Error("mount not bounded in retry pass")
			}
			if string(secret) != "private-passphrase" {
				t.Error("wrong secret")
			}
			return errors.New("private-passphrase subprocess diagnostics")
		},
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep: func(ctx context.Context, delay time.Duration) error {
			if stdout.Len() != 0 {
				t.Errorf("stdout written before final pass: %q", stdout.String())
			}
			timer.sleeps = append(timer.sleeps, delay)
			if got, want := strings.Count(stderr.String(), "retrying in "), len(timer.sleeps); got != want {
				t.Errorf("progress lines at sleep = %d, want %d", got, want)
			}
			timer.now = timer.now.Add(delay)
			return ctx.Err()
		},
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "3h2m"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	wantSleeps := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour}
	if !slices.Equal(timer.sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", timer.sleeps, wantSleeps)
	}
	if mounts != 8 || fake.calls.Load() != 8 {
		t.Errorf("mounts = %d, unseal calls = %d, want 8 and 8", mounts, fake.calls.Load())
	}
	if stdout.String() != "homes: mount_failed\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	wantProgress := "retrying in 2m0s: homes=mount_failed\n" +
		"retrying in 4m0s: homes=mount_failed\n" +
		"retrying in 8m0s: homes=mount_failed\n" +
		"retrying in 16m0s: homes=mount_failed\n" +
		"retrying in 32m0s: homes=mount_failed\n" +
		"retrying in 1h0m0s: homes=mount_failed\n" +
		"retrying in 1h0m0s: homes=mount_failed\n"
	if stderr.String() != wantProgress {
		t.Errorf("stderr = %q, want %q", stderr.String(), wantProgress)
	}
	if strings.Contains(stdout.String()+stderr.String(), "private-passphrase") {
		t.Error("secret or subprocess diagnostic exposed")
	}
}

func TestSynologyRetryPartialSuccessDoesNotResetBackoff(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media")

	timer := &fakeSynologyTimer{now: retryStart}
	mounted := map[string]struct{}{}
	attempts := map[string]int{}
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(_ context.Context, name string, _ []byte) error {
			attempts[name]++
			if name == "media" || attempts[name] == 1 {
				return errors.New("mount failed")
			}
			mounted[name] = struct{}{}
			return nil
		},
		mountState: func() (map[string]struct{}, error) { return mounted, nil },
		now:        timer.Now,
		sleep:      timer.Sleep,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "14m"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	wantSleeps := []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute}
	if !slices.Equal(timer.sleeps, wantSleeps) {
		t.Errorf("sleeps = %v, want %v", timer.sleeps, wantSleeps)
	}
	if attempts["homes"] != 2 || attempts["media"] != 4 {
		t.Errorf("attempts = %v, want homes=2 media=4", attempts)
	}
	if fake.calls.Load() != 6 {
		t.Errorf("unseal calls = %d, want 6", fake.calls.Load())
	}
	if stdout.String() != "homes: mounted\nmedia: mount_failed\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	wantProgress := "retrying in 2m0s: homes=mount_failed media=mount_failed\n" +
		"retrying in 4m0s: media=mount_failed\n" +
		"retrying in 8m0s: media=mount_failed\n"
	if stderr.String() != wantProgress {
		t.Errorf("stderr = %q, want %q", stderr.String(), wantProgress)
	}
}

func TestSynologyRetryTruncatedFinalSleep(t *testing.T) {
	t.Parallel()
	addr, _, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes")

	timer := &fakeSynologyTimer{now: retryStart}
	mounts := 0
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(context.Context, string, []byte) error {
			mounts++
			return errors.New("mount failed")
		},
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep: func(ctx context.Context, delay time.Duration) error {
			if timer.now.Add(delay).After(retryStart.Add(5 * time.Minute)) {
				t.Errorf("sleep %s passes retry deadline", delay)
			}
			if got := strings.Count(stderr.String(), "\n"); got != len(timer.sleeps)+1 {
				t.Errorf("progress lines at sleep = %d, want %d", got, len(timer.sleeps)+1)
			}
			timer.sleeps = append(timer.sleeps, delay)
			timer.now = timer.now.Add(delay)
			return ctx.Err()
		},
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "5m"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	wantSleeps := []time.Duration{2 * time.Minute, 3 * time.Minute}
	if !slices.Equal(timer.sleeps, wantSleeps) {
		t.Fatalf("sleeps = %v, want %v", timer.sleeps, wantSleeps)
	}
	if mounts != 3 {
		t.Errorf("passes = %d, want 3", mounts)
	}
	wantProgress := "retrying in 2m0s: homes=mount_failed\nretrying in 3m0s: homes=mount_failed\n"
	if stderr.String() != wantProgress {
		t.Errorf("stderr = %q, want %q", stderr.String(), wantProgress)
	}
	if stdout.String() != "homes: mount_failed\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestSynologyRetryDeadlineExhaustedDuringPass(t *testing.T) {
	t.Parallel()
	addr, _, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes")

	timer := &fakeSynologyTimer{now: retryStart}
	mounts := 0
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(context.Context, string, []byte) error {
			mounts++
			timer.now = timer.now.Add(3 * time.Minute)
			return errors.New("mount failed")
		},
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep:      timer.Sleep,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "2m"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	if len(timer.sleeps) != 0 || mounts != 1 {
		t.Errorf("sleeps = %v, passes = %d, want none and 1", timer.sleeps, mounts)
	}
	if stderr.Len() != 0 {
		t.Errorf("progress line written without retry: %q", stderr.String())
	}
	if stdout.String() != "homes: mount_failed\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestSynologyRetryRecoveryJSONSingleDocument(t *testing.T) {
	t.Parallel()
	const secret = "private-passphrase"
	addr, fake, cleanup := startScriptedUnsealer(t, func(call int64) ([]byte, error) {
		if call == 1 {
			return nil, status.Error(codes.Internal, secret+" rpc diagnostic")
		}
		return []byte(secret), nil
	})
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes", "media")

	timer := &fakeSynologyTimer{now: retryStart}
	mounted := map[string]struct{}{}
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(_ context.Context, name string, secret []byte) error {
			if string(secret) != "private-passphrase" {
				t.Error("wrong secret")
			}
			mounted[name] = struct{}{}
			return nil
		},
		mountState: func() (map[string]struct{}, error) { return mounted, nil },
		now:        timer.Now,
		sleep: func(ctx context.Context, delay time.Duration) error {
			if stdout.Len() != 0 {
				t.Errorf("stdout written before final pass: %q", stdout.String())
			}
			timer.sleeps = append(timer.sleeps, delay)
			timer.now = timer.now.Add(delay)
			return ctx.Err()
		},
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "10m", "--json"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if fake.calls.Load() != 3 {
		t.Errorf("unseal calls = %d, want 3", fake.calls.Load())
	}
	if !slices.Equal(timer.sleeps, []time.Duration{2 * time.Minute}) {
		t.Errorf("sleeps = %v, want [2m0s]", timer.sleeps)
	}
	if stderr.String() != "retrying in 2m0s: homes=unseal_failed\n" {
		t.Errorf("stderr = %q", stderr.String())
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
	if !decoded.Success || len(decoded.Shares) != 2 {
		t.Fatalf("decoded = %+v", decoded)
	}
	if decoded.Shares[0].Name != "homes" || decoded.Shares[0].Status != "mounted" ||
		decoded.Shares[1].Name != "media" || decoded.Shares[1].Status != "mounted" {
		t.Errorf("shares = %+v", decoded.Shares)
	}
	for _, forbidden := range []string{secret, "rpc diagnostic", addr, "blob"} {
		if strings.Contains(stdout.String()+stderr.String(), forbidden) {
			t.Errorf("output exposed %q", forbidden)
		}
	}
}

func TestSynologyInvalidBlobTerminalWithRetry(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	badBlob := writeSealedBlob(t, []byte("short"))
	validBlob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
	validContent, err := os.ReadFile(validBlob) // #nosec G304 -- test-owned blob
	if err != nil {
		t.Fatal(err)
	}
	writeSynologyShareEntries(t, cfg,
		fmt.Sprintf("{name: bad, sealed_blob: %q}", badBlob),
		fmt.Sprintf("{name: flaky, sealed_blob: %q}", validBlob))

	timer := &fakeSynologyTimer{now: retryStart}
	mountNames := []string{}
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(_ context.Context, name string, _ []byte) error {
			mountNames = append(mountNames, name)
			if len(mountNames) == 1 {
				return errors.New("mount failed")
			}
			return nil
		},
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep: func(ctx context.Context, delay time.Duration) error {
			if writeErr := os.WriteFile(badBlob, validContent, 0o600); writeErr != nil { // #nosec G703 -- test-owned blob
				t.Errorf("rewriting bad blob: %v", writeErr)
			}
			timer.sleeps = append(timer.sleeps, delay)
			timer.now = timer.now.Add(delay)
			return ctx.Err()
		},
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "1h"})
	err = cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	if !slices.Equal(timer.sleeps, []time.Duration{2 * time.Minute}) {
		t.Errorf("sleeps = %v, want one 2m sleep", timer.sleeps)
	}
	if fake.calls.Load() != 2 {
		t.Errorf("unseal calls = %d, want 2", fake.calls.Load())
	}
	if strings.Join(mountNames, ",") != "flaky,flaky" {
		t.Errorf("mount names = %v, want flaky,flaky", mountNames)
	}
	if stdout.String() != "bad: invalid_blob\nflaky: mounted\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if stderr.String() != "retrying in 2m0s: flaky=mount_failed\n" {
		t.Errorf("stderr = %q", stderr.String())
	}
}

func TestSynologyRetryForFlagValidation(t *testing.T) {
	t.Parallel()
	cmd := newSynologyCmd()
	flag := cmd.Flags().Lookup("retry-for")
	if flag == nil || flag.DefValue != "0s" {
		t.Fatalf("retry-for default = %v, want 0s", flag)
	}

	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	validCfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, validCfg, "homes")
	missingCfg := validCfg + ".missing"
	for _, configPath := range []string{missingCfg, validCfg} {
		mounts := 0
		snapshots := 0
		deps := synologyDeps{
			mount: func(context.Context, string, []byte) error { mounts++; return nil },
			mountState: func() (map[string]struct{}, error) {
				snapshots++
				return map[string]struct{}{}, nil
			},
			now:   time.Now,
			sleep: sleepContext,
		}
		cmd := newQuietSynologyCmd(deps)
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		cmd.SetArgs([]string{"--config", configPath, "--insecure-dev", "--retry-for=-1s"})
		err := cmd.ExecuteContext(t.Context())
		if err == nil || !strings.Contains(err.Error(), "retry-for") {
			t.Fatalf("config %s: err = %v, want retry-for validation error", configPath, err)
		}
		if mounts != 0 || snapshots != 0 || fake.calls.Load() != 0 {
			t.Errorf("config %s: mounts=%d snapshots=%d calls=%d, want all zero", configPath, mounts, snapshots, fake.calls.Load())
		}
	}
}

func TestSynologyRetryZeroWindowRunsOnePass(t *testing.T) {
	t.Parallel()
	addr, _, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShares(t, cfg, "homes")

	timer := &fakeSynologyTimer{now: retryStart}
	mounts := 0
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount: func(context.Context, string, []byte) error {
			mounts++
			return errors.New("mount failed")
		},
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep:      timer.Sleep,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for=0s"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	if mounts != 1 || len(timer.sleeps) != 0 {
		t.Errorf("passes = %d, sleeps = %v, want 1 and none", mounts, timer.sleeps)
	}
	if stderr.Len() != 0 {
		t.Errorf("progress line written for zero window: %q", stderr.String())
	}
	if stdout.String() != "homes: mount_failed\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestSynologyRetryTerminalOnlyStopsWithoutRetry(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	badBlob := writeSealedBlob(t, []byte("short"))
	writeSynologyShareEntries(t, cfg, fmt.Sprintf("{name: bad, sealed_blob: %q}", badBlob))

	timer := &fakeSynologyTimer{now: retryStart}
	mounts := 0
	var stdout, stderr bytes.Buffer
	deps := synologyDeps{
		mount:      func(context.Context, string, []byte) error { mounts++; return nil },
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep:      timer.Sleep,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "1h"})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || err.Error() != "one or more shares failed" {
		t.Fatalf("err = %v, want one or more shares failed", err)
	}
	if len(timer.sleeps) != 0 || fake.calls.Load() != 0 || mounts != 0 {
		t.Errorf("sleeps=%v calls=%d mounts=%d, want all zero", timer.sleeps, fake.calls.Load(), mounts)
	}
	if stderr.Len() != 0 {
		t.Errorf("progress line written for terminal-only failures: %q", stderr.String())
	}
	if stdout.String() != "bad: invalid_blob\n" {
		t.Errorf("stdout = %q", stdout.String())
	}
}

func TestSynologyRetryCancellation(t *testing.T) {
	t.Parallel()
	t.Run("during sleep", func(t *testing.T) {
		t.Parallel()
		addr, _, cleanup := startCountingUnsealer(t, []byte("passphrase"))
		defer cleanup()
		cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
		writeSynologyShares(t, cfg, "homes")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		timer := &fakeSynologyTimer{now: retryStart}
		mounts := 0
		var stdout, stderr bytes.Buffer
		deps := synologyDeps{
			mount: func(context.Context, string, []byte) error {
				mounts++
				return errors.New("mount failed")
			},
			mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
			now:        timer.Now,
			sleep: func(ctx context.Context, delay time.Duration) error {
				timer.sleeps = append(timer.sleeps, delay)
				cancel()
				return ctx.Err()
			},
		}
		cmd := newQuietSynologyCmd(deps)
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "1h", "--json"})
		err := cmd.ExecuteContext(ctx)
		if err == nil || !strings.HasPrefix(err.Error(), "synology canceled:") || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want synology canceled wrapping context.Canceled", err)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want no final output", stdout.String())
		}
		if stderr.String() != "retrying in 2m0s: homes=mount_failed\n" {
			t.Errorf("stderr = %q, want one progress line", stderr.String())
		}
		if mounts != 1 || len(timer.sleeps) != 1 {
			t.Errorf("passes = %d, sleeps = %v, want 1 and one sleep", mounts, timer.sleeps)
		}
	})
	t.Run("during pass", func(t *testing.T) {
		t.Parallel()
		addr, fake, cleanup := startCountingUnsealer(t, []byte("passphrase"))
		defer cleanup()
		cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
		writeSynologyShares(t, cfg, "homes", "media")

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		var stdout, stderr bytes.Buffer
		mountNames := []string{}
		deps := synologyDeps{
			mount: func(context.Context, string, []byte) error {
				mountNames = append(mountNames, "mount")
				cancel()
				return nil
			},
			mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
			now:        time.Now,
			sleep:      sleepContext,
		}
		cmd := newQuietSynologyCmd(deps)
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "1h", "--json"})
		err := cmd.ExecuteContext(ctx)
		if err == nil || !strings.HasPrefix(err.Error(), "synology canceled:") || !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want synology canceled wrapping context.Canceled", err)
		}
		if stdout.Len() != 0 {
			t.Errorf("stdout = %q, want no final output", stdout.String())
		}
		if stderr.Len() != 0 {
			t.Errorf("stderr = %q, want no progress line", stderr.String())
		}
		if len(mountNames) != 1 || fake.calls.Load() != 1 {
			t.Errorf("mounts = %d, unseal calls = %d, want 1 and 1", len(mountNames), fake.calls.Load())
		}
	})
}
