package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/maruina/azath/internal/config"
	"github.com/maruina/azath/internal/fsutil"
)

const (
	maxStateFileSize  = 64 << 10
	maxStatePathLen   = 4096
	stateFileMode     = 0o644
	stateTimestampKey = "azath_last_unseal_success_timestamp"
)

// validateStatePath rejects unusable --state-file values before any config
// load or mount-state read. It runs only when the flag was set explicitly.
func validateStatePath(path string) error {
	switch {
	case path == "":
		return errors.New("state-file must not be empty")
	case strings.ContainsRune(path, '\x00'):
		return errors.New("state-file must not contain NUL")
	case len(path) > maxStatePathLen:
		return fmt.Errorf("state-file is %d bytes, maximum is %d", len(path), maxStatePathLen)
	}
	return nil
}

// writeSynologyStateFile renders and atomically writes the node-exporter
// textfile for one completed pass. A pass with every configured share mounted
// updates the success timestamp to now; any other pass carries the timestamp
// of the existing file forward (0 when there is none). The parent directory
// must already exist.
func writeSynologyStateFile(path string, cfg *config.ClientConfig, statuses []string, now time.Time) error {
	timestamp := priorStateTimestamp(path)
	if allSharesMounted(statuses) {
		timestamp = now.Unix()
	}
	content := renderStateFile(cfg, statuses, timestamp)
	if err := fsutil.WriteMode(path, content, stateFileMode); err != nil {
		return fmt.Errorf("writing state file: %w", err)
	}
	return nil
}

func allSharesMounted(statuses []string) bool {
	for _, status := range statuses {
		if status != "mounted" {
			return false
		}
	}
	return true
}

// renderStateFile renders the Prometheus text format 0.0.4 content for one
// completed pass: one azath_share_mounted sample per configured share in
// config order, followed by the success timestamp. Share names are already
// validated by shareNameRegex, so %q quoting cannot introduce escapes.
// It stays a pure function of its arguments.
func renderStateFile(cfg *config.ClientConfig, statuses []string, timestamp int64) []byte {
	var b strings.Builder
	b.WriteString("# HELP azath_share_mounted Whether the configured share is mounted (1) or not (0).\n")
	b.WriteString("# TYPE azath_share_mounted gauge\n")
	for i, share := range cfg.Shares {
		value := 0
		if statuses[i] == "mounted" {
			value = 1
		}
		fmt.Fprintf(&b, "azath_share_mounted{share=%q} %d\n", share.Name, value)
	}
	b.WriteString("# HELP " + stateTimestampKey + " Unix time of the last completed pass with all configured shares mounted.\n")
	b.WriteString("# TYPE " + stateTimestampKey + " gauge\n")
	fmt.Fprintf(&b, "%s %d\n", stateTimestampKey, timestamp)
	return []byte(b.String())
}

// priorStateTimestamp returns the success timestamp of the existing state
// file, or 0 when the file is missing, unreadable, oversized, or malformed.
// Prior-file problems never fail a pass.
func priorStateTimestamp(path string) int64 {
	data, err := readBounded(path, maxStateFileSize)
	if err != nil {
		return 0
	}
	return parseStateTimestamp(data)
}

// parseStateTimestamp extracts the stateTimestampKey sample value. A malformed
// sample line makes the whole file malformed and yields 0.
func parseStateTimestamp(data []byte) int64 {
	for _, line := range strings.Split(string(data), "\n") {
		rest, ok := strings.CutPrefix(line, stateTimestampKey)
		if !ok {
			continue
		}
		value, ok := parseNonNegativeDecimal(strings.TrimSpace(rest))
		if !ok {
			return 0
		}
		return value
	}
	return 0
}

// parseNonNegativeDecimal accepts only digit strings that fit in an int64, so
// signed, fractional, and out-of-range values stay invalid.
func parseNonNegativeDecimal(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
	}
	value, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}
