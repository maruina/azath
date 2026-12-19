package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/prometheus/common/expfmt"
	"github.com/prometheus/common/model"

	"github.com/maruina/azath/internal/config"
)

var stateNow = time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

func parseStateFile(t *testing.T, path string) map[string]*dto.MetricFamily {
	t.Helper()
	content, err := os.ReadFile(path) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatalf("reading state file: %v", err)
	}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(content))
	if err != nil {
		t.Fatalf("parsing state file %q: %v", content, err)
	}
	return families
}

func stateShareValue(t *testing.T, families map[string]*dto.MetricFamily, name string) float64 {
	t.Helper()
	family, ok := families["azath_share_mounted"]
	if !ok {
		t.Fatal("missing azath_share_mounted family")
	}
	for _, metric := range family.Metric {
		for _, label := range metric.Label {
			if label.GetName() == "share" && label.GetValue() == name {
				return metric.Gauge.GetValue()
			}
		}
	}
	t.Errorf("missing share sample %q in %+v", name, family)
	return -1
}

func stateTimestampValue(t *testing.T, families map[string]*dto.MetricFamily) float64 {
	t.Helper()
	family, ok := families[stateTimestampKey]
	if !ok {
		t.Fatal("missing azath_last_unseal_success_timestamp family")
	}
	if len(family.Metric) != 1 {
		t.Fatalf("timestamp family has %d samples, want 1", len(family.Metric))
	}
	return family.Metric[0].Gauge.GetValue()
}

func TestValidateStatePath(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		path    string
		wantErr string
	}{
		{name: "valid path", path: "/var/lib/node_exporter/textfile/azath.prom"},
		{name: "empty", path: "", wantErr: "state-file must not be empty"},
		{name: "NUL byte", path: "path\x00name", wantErr: "state-file must not contain NUL"},
		{name: "too long", path: strings.Repeat("a", maxStatePathLen+1), wantErr: "state-file is 4097 bytes, maximum is 4096"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := validateStatePath(tt.path)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || err.Error() != tt.wantErr {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestRenderStateFile(t *testing.T) {
	t.Parallel()
	cfg := &config.ClientConfig{Shares: []config.ShareConfig{{Name: "homes"}, {Name: "media"}, {Name: "backup"}}}
	statuses := []string{"mounted", "invalid_blob", "unseal_failed"}
	parser := expfmt.NewTextParser(model.UTF8Validation)
	families, err := parser.TextToMetricFamilies(bytes.NewReader(renderStateFile(cfg, statuses, 1700000000)))
	if err != nil {
		t.Fatalf("parsing rendered file: %v", err)
	}
	if len(families) != 2 {
		t.Fatalf("families = %d, want 2", len(families))
	}
	for i, want := range []struct {
		name  string
		value float64
	}{
		{"homes", 1}, {"media", 0}, {"backup", 0},
	} {
		if got := stateShareValue(t, families, want.name); got != want.value {
			t.Errorf("share %d value = %v, want %v", i, got, want.value)
		}
	}
	// Config order must be preserved in the sample order of the family.
	family := families["azath_share_mounted"]
	for i, metric := range family.Metric {
		if got := metric.Label[0].GetValue(); got != cfg.Shares[i].Name {
			t.Errorf("sample %d label = %q, want %q", i, got, cfg.Shares[i].Name)
		}
	}
	if got := stateTimestampValue(t, families); got != 1700000000 {
		t.Errorf("timestamp = %v, want 1700000000", got)
	}
}

func TestParseStateTimestamp(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name string
		file string
		want int64
	}{
		{name: "valid file", file: "# HELP azath_share_mounted x\n# TYPE azath_share_mounted gauge\nazath_share_mounted{share=\"homes\"} 1\n# HELP " + stateTimestampKey + " t\n# TYPE " + stateTimestampKey + " gauge\n" + stateTimestampKey + " 1700000000\n", want: 1700000000},
		{name: "trailing whitespace", file: stateTimestampKey + "  42  \n", want: 42},
		{name: "missing file content", file: "", want: 0},
		{name: "only share metrics", file: "azath_share_mounted{share=\"homes\"} 1\n", want: 0},
		{name: "negative value", file: stateTimestampKey + " -5\n", want: 0},
		{name: "fractional value", file: stateTimestampKey + " 1.5\n", want: 0},
		{name: "non-numeric value", file: stateTimestampKey + " abc\n", want: 0},
		{name: "overflow value", file: stateTimestampKey + " 99999999999999999999\n", want: 0},
		{name: "other metric with prefix name", file: stateTimestampKey + "_extra 5\n", want: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := parseStateTimestamp([]byte(tt.file)); got != tt.want {
				t.Errorf("parseStateTimestamp = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestSynologyStateFileSuccess(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
	defer closeServer()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}",
		"{name: media, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")
	statePath := filepath.Join(t.TempDir(), "state.prom")

	deps := synologyTestDeps(func(context.Context, string, []byte) error { return nil })
	deps.now = func() time.Time { return stateNow }
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--state-file", statePath})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	families := parseStateFile(t, statePath)
	if got := stateShareValue(t, families, "homes"); got != 1 {
		t.Errorf("homes = %v, want 1", got)
	}
	if got := stateShareValue(t, families, "media"); got != 1 {
		t.Errorf("media = %v, want 1", got)
	}
	if got := stateTimestampValue(t, families); got != float64(stateNow.Unix()) {
		t.Errorf("timestamp = %v, want %d", got, stateNow.Unix())
	}
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o644 {
		t.Errorf("mode = %o, want 644", got)
	}
	if tmpFiles := leftoverStateTempFiles(t, filepath.Dir(statePath)); len(tmpFiles) != 0 {
		t.Errorf("leftover temp files: %v", tmpFiles)
	}
}

func TestSynologyStateFilePartialFailurePreservesTimestamp(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
	defer closeServer()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}",
		"{name: media, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.prom")
	if err := os.WriteFile(statePath, []byte(stateTimestampKey+" 1700000000\n"), 0o644); err != nil { // #nosec G304,G306 -- test-owned state file
		t.Fatal(err)
	}
	deps := synologyTestDeps(func(_ context.Context, name string, _ []byte) error {
		if name == "media" {
			return errors.New("mount failed")
		}
		return nil
	})
	deps.now = func() time.Time { return stateNow }
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--state-file", statePath})
	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("partial failure returned success")
	}
	families := parseStateFile(t, statePath)
	if got := stateShareValue(t, families, "homes"); got != 1 {
		t.Errorf("homes = %v, want 1", got)
	}
	if got := stateShareValue(t, families, "media"); got != 0 {
		t.Errorf("media = %v, want 0", got)
	}
	if got := stateTimestampValue(t, families); got != 1700000000 {
		t.Errorf("timestamp = %v, want preserved 1700000000", got)
	}
}

func TestSynologyStateFilePriorFileProblemsYieldZeroTimestamp(t *testing.T) {
	t.Parallel()
	// Each subtest starts its own fake unsealer: a parent-level server stops
	// before parallel subtests resume.
	tests := []struct {
		name string
		seed func(t *testing.T, statePath string)
	}{
		{name: "missing prior file", seed: func(*testing.T, string) {}},
		{name: "malformed prior file", seed: func(t *testing.T, statePath string) {
			if err := os.WriteFile(statePath, []byte(stateTimestampKey+" not-a-number\n"), 0o644); err != nil { // #nosec G306 -- test-owned state file
				t.Fatal(err)
			}
		}},
		{name: "oversized prior file", seed: func(t *testing.T, statePath string) {
			if err := os.WriteFile(statePath, bytes.Repeat([]byte("x"), maxStateFileSize+1), 0o644); err != nil { // #nosec G306 -- test-owned state file
				t.Fatal(err)
			}
		}},
		{name: "unreadable prior file", seed: func(t *testing.T, statePath string) {
			if err := os.WriteFile(statePath, []byte(stateTimestampKey+" 1700000000\n"), 0o000); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
			defer closeServer()
			blob := writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))
			cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
			writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+blob+"}")
			statePath := filepath.Join(t.TempDir(), "state.prom")
			tt.seed(t, statePath)

			deps := synologyTestDeps(func(context.Context, string, []byte) error { return nil })
			deps.now = func() time.Time { return stateNow }
			cmd := newQuietSynologyCmd(deps)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--state-file", statePath})
			if err := cmd.ExecuteContext(t.Context()); err != nil {
				t.Fatalf("execute failed: %v", err)
			}
			families := parseStateFile(t, statePath)
			if got := stateShareValue(t, families, "homes"); got != 1 {
				t.Errorf("homes = %v, want 1", got)
			}
			if got := stateTimestampValue(t, families); got != float64(stateNow.Unix()) {
				t.Errorf("timestamp = %v, want %d from successful pass", got, stateNow.Unix())
			}
		})
	}
}

func TestSynologyStateFileRewrittenEachRetryPass(t *testing.T) {
	t.Parallel()
	const secret = "private-passphrase"
	addr, fake, cleanup := startScriptedUnsealer(t, func(call int64) ([]byte, error) {
		if call == 1 {
			return nil, errors.New("rpc failure")
		}
		return []byte(secret), nil
	})
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")
	statePath := filepath.Join(t.TempDir(), "state.prom")

	timer := &fakeSynologyTimer{now: retryStart}
	deps := synologyDeps{
		mount:      func(context.Context, string, []byte) error { return nil },
		mountState: func() (map[string]struct{}, error) { return map[string]struct{}{}, nil },
		now:        timer.Now,
		sleep:      timer.Sleep,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "10m", "--state-file", statePath})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	if fake.calls.Load() != 2 {
		t.Fatalf("unseal calls = %d, want 2", fake.calls.Load())
	}

	// The failed first pass wrote share 0 and timestamp 0 before retrying.
	// The successful second pass rewrote share 1 and the pass completion time.
	families := parseStateFile(t, statePath)
	if got := stateShareValue(t, families, "homes"); got != 1 {
		t.Errorf("homes = %v, want 1 after successful retry pass", got)
	}
	if got := stateTimestampValue(t, families); got != float64(timer.now.Unix()) || got == 0 {
		t.Errorf("timestamp = %v, want nonzero pass completion time %d", got, timer.now.Unix())
	}
}

func TestSynologyStateFileWriteFailureStopsRetries(t *testing.T) {
	t.Parallel()
	addr, fake, cleanup := startCountingUnsealer(t, []byte("private-passphrase"))
	defer cleanup()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")

	deps := synologyTestDeps(func(context.Context, string, []byte) error { return nil })
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	// The parent directory does not exist, so the first state write fails.
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--retry-for", "1h",
		"--state-file", filepath.Join(t.TempDir(), "missing", "state.prom")})
	err := cmd.ExecuteContext(t.Context())
	if err == nil || !strings.Contains(err.Error(), "writing state file:") {
		t.Fatalf("err = %v, want writing state file error", err)
	}
	if fake.calls.Load() != 1 {
		t.Errorf("unseal calls = %d, want 1 with retries stopped", fake.calls.Load())
	}
}

func TestSynologyStateFileAbsentFlagLeavesFileUnchanged(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
	defer closeServer()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.prom")
	content := []byte(stateTimestampKey + " 1700000000\n")
	if err := os.WriteFile(statePath, content, 0o644); err != nil { // #nosec G304,G306 -- test-owned state file
		t.Fatal(err)
	}

	var output bytes.Buffer
	deps := synologyTestDeps(func(context.Context, string, []byte) error { return nil })
	deps.now = func() time.Time { return stateNow }
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev"})
	if err := cmd.ExecuteContext(t.Context()); err != nil {
		t.Fatalf("execute failed: %v", err)
	}
	after, err := os.ReadFile(statePath) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, after) {
		t.Errorf("state file changed without flag: %q", after)
	}
	if tmpFiles := leftoverStateTempFiles(t, dir); len(tmpFiles) != 0 {
		t.Errorf("leftover temp files: %v", tmpFiles)
	}
	if output.String() != "homes: mounted\n" {
		t.Errorf("output = %q", output.String())
	}
}

func TestSynologyStateFileInvalidValuesFailBeforeConfigLoad(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		value   string
		wantErr string
	}{
		{name: "empty", value: "", wantErr: "state-file must not be empty"},
		{name: "NUL byte", value: "path\x00name", wantErr: "state-file must not contain NUL"},
		{name: "too long", value: strings.Repeat("a", maxStatePathLen+1), wantErr: "state-file is 4097 bytes, maximum is 4096"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			// A missing config proves validation fails before config load.
			deps := synologyDeps{
				mount:      func(context.Context, string, []byte) error { t.Error("mounted"); return nil },
				mountState: func() (map[string]struct{}, error) { t.Error("mount state read"); return nil, nil },
				now:        time.Now,
				sleep:      sleepContext,
			}
			cmd := newQuietSynologyCmd(deps)
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs([]string{"--config", "missing-config.yaml", "--state-file", tt.value})
			err := cmd.ExecuteContext(t.Context())
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestSynologyStateFilePrePassErrorLeavesFileUnchanged(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.prom")
	content := []byte(stateTimestampKey + " 1700000000\n")
	if err := os.WriteFile(statePath, content, 0o644); err != nil { // #nosec G304,G306 -- test-owned state file
		t.Fatal(err)
	}
	deps := synologyDeps{
		mount:      func(context.Context, string, []byte) error { t.Error("mounted"); return nil },
		mountState: func() (map[string]struct{}, error) { t.Error("mount state read"); return nil, nil },
		now:        func() time.Time { return stateNow },
		sleep:      sleepContext,
	}
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", "missing-config.yaml", "--state-file", statePath})
	if err := cmd.ExecuteContext(t.Context()); err == nil {
		t.Fatal("missing config succeeded")
	}
	after, err := os.ReadFile(statePath) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, after) {
		t.Errorf("state file changed on pre-pass error: %q", after)
	}
	if tmpFiles := leftoverStateTempFiles(t, dir); len(tmpFiles) != 0 {
		t.Errorf("leftover temp files: %v", tmpFiles)
	}
}

func TestSynologyStateFileCancellationInsidePassLeavesFileUnchanged(t *testing.T) {
	t.Parallel()
	addr, closeServer := startFakeUnsealer(t, []byte("private-passphrase"), false)
	defer closeServer()
	cfg := writeClientConfigWithEndpoints(t, e2eDeviceUUID, addr)
	writeSynologyShareEntries(t, cfg, "{name: homes, sealed_blob: "+writeSealedBlob(t, bytes.Repeat([]byte{1}, 40))+"}")
	dir := t.TempDir()
	statePath := filepath.Join(dir, "state.prom")
	content := []byte(stateTimestampKey + " 1700000000\n")
	if err := os.WriteFile(statePath, content, 0o644); err != nil { // #nosec G304,G306 -- test-owned state file
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	deps := synologyTestDeps(func(context.Context, string, []byte) error { t.Error("mounted after cancellation"); return nil })
	deps.now = func() time.Time { return stateNow }
	cmd := newQuietSynologyCmd(deps)
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"--config", cfg, "--insecure-dev", "--state-file", statePath})
	if err := cmd.ExecuteContext(ctx); err == nil {
		t.Fatal("cancellation succeeded")
	}
	after, err := os.ReadFile(statePath) // #nosec G304 -- test-owned path
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(content, after) {
		t.Errorf("state file changed on cancellation: %q", after)
	}
	if tmpFiles := leftoverStateTempFiles(t, dir); len(tmpFiles) != 0 {
		t.Errorf("leftover temp files: %v", tmpFiles)
	}
}

func leftoverStateTempFiles(t *testing.T, dir string) []string {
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

func TestSynologyStateFileFlagRegistration(t *testing.T) {
	t.Parallel()
	flag := newSynologyCmd().Flags().Lookup("state-file")
	if flag == nil {
		t.Fatal("state-file flag missing")
	}
	if flag.DefValue != "" {
		t.Errorf("state-file default = %q, want empty", flag.DefValue)
	}
}
