package playprogress

import (
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/configfile"
	"go.uber.org/fx/fxtest"
)

func startService(t *testing.T, cfg *config.Config, store *configfile.Store) (*Service, func()) {
	t.Helper()
	lc := fxtest.NewLifecycle(t)
	svc := NewService(lc, cfg, store)
	lc.RequireStart()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		lc.RequireStop()
	}
	t.Cleanup(stop)
	return svc, stop
}

func testConfig(dir string, maxEntries int) *config.Config {
	return &config.Config{DatabaseDir: dir, PlaybackProgressMaxEntries: maxEntries}
}

// useClock replaces the service clock with a manually advanced fake clock.
func useClock(svc *Service, start time.Time) func(time.Duration) {
	current := start
	svc.now = func() time.Time { return current }
	return func(delta time.Duration) { current = current.Add(delta) }
}

func mustGet(t *testing.T, svc *Service, path string) *Progress {
	t.Helper()
	progress, err := svc.Get(path)
	if err != nil {
		t.Fatalf("Get(%q) error: %v", path, err)
	}
	return progress
}

func mustPut(t *testing.T, svc *Service, path string, position, duration float64, wantSaved bool) {
	t.Helper()
	saved, err := svc.Put(path, position, duration)
	if err != nil {
		t.Fatalf("Put(%q, %v, %v) error: %v", path, position, duration, err)
	}
	if saved != wantSaved {
		t.Fatalf("Put(%q, %v, %v) saved = %v, want %v", path, position, duration, saved, wantSaved)
	}
}

func TestPutGetDelete(t *testing.T) {
	dir := t.TempDir()
	svc, _ := startService(t, testConfig(dir, 30), nil)
	advance := useClock(svc, time.UnixMilli(1000))

	if got := mustGet(t, svc, "room/a.flv"); got != nil {
		t.Fatalf("Get on empty db = %+v, want nil", got)
	}

	mustPut(t, svc, "room/2026/a.flv", 12.5, 100, true)
	got := mustGet(t, svc, "room/2026/a.flv")
	if got == nil {
		t.Fatal("Get after Put returned nil")
	}
	if got.Path != "room/2026/a.flv" || got.PositionSec != 12.5 || got.DurationSec != 100 || got.UpdatedAtMs != 1000 {
		t.Fatalf("stored progress = %+v", got)
	}

	// Stored JSON uses exactly the frozen field set.
	raw, err := svc.currentBucket().Get([]byte("room/2026/a.flv"))
	if err != nil {
		t.Fatalf("read stored value: %v", err)
	}
	var fields map[string]any
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("stored value is not JSON: %v (%s)", err, raw)
	}
	if len(fields) != 4 {
		t.Fatalf("stored JSON has %d fields, want 4: %s", len(fields), raw)
	}
	for _, key := range []string{"path", "positionSec", "durationSec", "updatedAtMs"} {
		if _, ok := fields[key]; !ok {
			t.Fatalf("stored JSON missing %q: %s", key, raw)
		}
	}

	// Overwrite updates the record in place.
	advance(50 * time.Millisecond)
	mustPut(t, svc, "room/2026/a.flv", 20, 100, true)
	got = mustGet(t, svc, "room/2026/a.flv")
	if got.PositionSec != 20 || got.UpdatedAtMs != 1050 {
		t.Fatalf("updated progress = %+v", got)
	}

	if err := svc.Delete("room/2026/a.flv"); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if got := mustGet(t, svc, "room/2026/a.flv"); got != nil {
		t.Fatalf("Get after Delete = %+v, want nil", got)
	}
	// Delete is idempotent.
	if err := svc.Delete("room/2026/a.flv"); err != nil {
		t.Fatalf("Delete missing: %v", err)
	}

	dbPath := filepath.Join(dir, "playback_progress.db")
	if st, err := os.Stat(dbPath); err != nil || st.IsDir() {
		t.Fatalf("expected database file %s: %v", dbPath, err)
	}
}

func TestPathNormalization(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 30), nil)

	mustPut(t, svc, "a/./b//c.flv", 1, 10, true)
	got := mustGet(t, svc, "a/b/c.flv")
	if got == nil || got.Path != "a/b/c.flv" {
		t.Fatalf("normalized record = %+v", got)
	}
	// A path that cleans to the same relative path finds the same record.
	if got := mustGet(t, svc, "a/../a/b/c.flv"); got == nil || got.Path != "a/b/c.flv" {
		t.Fatalf("Get with dot segment = %+v", got)
	}
	if err := svc.Delete("a/./b//c.flv"); err != nil {
		t.Fatalf("Delete normalized: %v", err)
	}
	if got := mustGet(t, svc, "a/b/c.flv"); got != nil {
		t.Fatalf("record not deleted: %+v", got)
	}

	// Spaces and non-ASCII paths are valid keys.
	mustPut(t, svc, "房间/视频 1.flv", 5, 100, true)
	if got := mustGet(t, svc, "房间/视频 1.flv"); got == nil || got.Path != "房间/视频 1.flv" {
		t.Fatalf("unicode record = %+v", got)
	}
}

func TestFinishedRule(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 30), nil)

	tests := []struct {
		name      string
		duration  float64
		position  float64
		wantSaved bool
	}{
		{"short video before threshold", 5, 3.99, true},
		{"short video at threshold", 5, 4, false},
		{"medium video before threshold", 100, 97.99, true},
		{"medium video at threshold", 100, 98, false},
		{"long video before threshold", 1000, 989.99, true},
		{"long video at threshold", 1000, 990, false},
		{"long video past threshold", 1000, 1000, false},
		{"unknown duration never finishes", 0, 9999, true},
		{"tiny duration at zero position", 0.5, 0, false},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path := "case-" + tt.name + ".flv"
			// Seed a record with unknown duration so the watched branch can be
			// observed removing it.
			mustPut(t, svc, path, 1, 0, true)
			if got := mustGet(t, svc, path); got == nil {
				t.Fatalf("seed record missing (case %d)", i)
			}
			saved, err := svc.Put(path, tt.position, tt.duration)
			if err != nil {
				t.Fatalf("Put: %v", err)
			}
			if saved != tt.wantSaved {
				t.Fatalf("saved = %v, want %v", saved, tt.wantSaved)
			}
			got := mustGet(t, svc, path)
			if tt.wantSaved && got == nil {
				t.Fatal("saved record missing")
			}
			if !tt.wantSaved && got != nil {
				t.Fatalf("watched record not removed: %+v", got)
			}
		})
	}

	// Finishing one file keeps the other records.
	mustPut(t, svc, "keep.flv", 10, 100, true)
	mustPut(t, svc, "finish.flv", 10, 100, true)
	mustPut(t, svc, "finish.flv", 100, 100, false)
	if mustGet(t, svc, "keep.flv") == nil {
		t.Fatal("finishing one file removed another record")
	}
	if mustGet(t, svc, "finish.flv") != nil {
		t.Fatal("finished record still present")
	}
}

func TestCapacityEviction(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 3), nil)
	advance := useClock(svc, time.UnixMilli(1000))

	mustPut(t, svc, "a.flv", 1, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "b.flv", 2, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "c.flv", 3, 100, true)
	if mustGet(t, svc, "a.flv") == nil || mustGet(t, svc, "b.flv") == nil || mustGet(t, svc, "c.flv") == nil {
		t.Fatal("records missing before reaching capacity")
	}

	// Fourth record evicts the oldest (a).
	advance(time.Millisecond)
	mustPut(t, svc, "d.flv", 4, 100, true)
	if mustGet(t, svc, "a.flv") != nil {
		t.Fatal("oldest record a was not evicted")
	}
	for _, path := range []string{"b.flv", "c.flv", "d.flv"} {
		if mustGet(t, svc, path) == nil {
			t.Fatalf("record %s missing after eviction", path)
		}
	}

	// Rewriting b refreshes its updatedAtMs, so c becomes the oldest.
	advance(time.Millisecond)
	mustPut(t, svc, "b.flv", 22, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "e.flv", 5, 100, true)
	if mustGet(t, svc, "c.flv") != nil {
		t.Fatal("oldest record c was not evicted")
	}
	for _, path := range []string{"b.flv", "d.flv", "e.flv"} {
		if mustGet(t, svc, path) == nil {
			t.Fatalf("record %s missing after second eviction", path)
		}
	}
	if got := mustGet(t, svc, "b.flv"); got.PositionSec != 22 {
		t.Fatalf("refreshed b = %+v", got)
	}
}

func TestCapacityOne(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 1), nil)
	advance := useClock(svc, time.UnixMilli(1000))

	mustPut(t, svc, "x.flv", 1, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "y.flv", 2, 100, true)
	if mustGet(t, svc, "x.flv") != nil {
		t.Fatal("x should be evicted with capacity 1")
	}
	if mustGet(t, svc, "y.flv") == nil {
		t.Fatal("y should be kept with capacity 1")
	}
}

func TestDisabledMemory(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 0), nil)

	saved, err := svc.Put("a.flv", 10, 100)
	if err != nil || saved {
		t.Fatalf("Put with capacity 0 = (%v, %v), want (false, nil)", saved, err)
	}
	if got := mustGet(t, svc, "a.flv"); got != nil {
		t.Fatalf("Get with capacity 0 = %+v, want nil", got)
	}
	if err := svc.Delete("a.flv"); err != nil {
		t.Fatalf("Delete with capacity 0: %v", err)
	}
}

func TestDisabledMemoryHidesExistingRecords(t *testing.T) {
	dir := t.TempDir()
	cfg := testConfig(dir, 5)
	svc, _ := startService(t, cfg, nil)

	mustPut(t, svc, "a.flv", 10, 100, true)

	// 0 closes memory: reads look empty and writes are skipped.
	cfg.PlaybackProgressMaxEntries = 0
	if got := mustGet(t, svc, "a.flv"); got != nil {
		t.Fatalf("Get while disabled = %+v, want nil", got)
	}
	saved, err := svc.Put("b.flv", 10, 100)
	if err != nil || saved {
		t.Fatalf("Put while disabled = (%v, %v), want (false, nil)", saved, err)
	}

	// Re-enabling makes the preserved records visible again; the write made
	// while disabled was not stored.
	cfg.PlaybackProgressMaxEntries = 5
	if got := mustGet(t, svc, "a.flv"); got == nil || got.PositionSec != 10 {
		t.Fatalf("Get after re-enable = %+v", got)
	}
	if got := mustGet(t, svc, "b.flv"); got != nil {
		t.Fatalf("record written while disabled = %+v, want nil", got)
	}
}

func TestDatabaseOpenFailureDisablesMemory(t *testing.T) {
	dir := t.TempDir()
	// Make DATABASE_DIR/playback_progress.db a directory so bbolt cannot open it.
	if err := os.Mkdir(filepath.Join(dir, "playback_progress.db"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, _ := startService(t, testConfig(dir, 30), nil)

	saved, err := svc.Put("a.flv", 10, 100)
	if err != nil || saved {
		t.Fatalf("Put with unavailable db = (%v, %v), want (false, nil)", saved, err)
	}
	if got := mustGet(t, svc, "a.flv"); got != nil {
		t.Fatalf("Get with unavailable db = %+v, want nil", got)
	}
	if err := svc.Delete("a.flv"); err != nil {
		t.Fatalf("Delete with unavailable db: %v", err)
	}
}

func TestPersistenceAcrossReopen(t *testing.T) {
	dir := t.TempDir()

	svcA, stopA := startService(t, testConfig(dir, 30), nil)
	mustPut(t, svcA, "a.flv", 12.5, 100, true)
	mustPut(t, svcA, "b.flv", 3, 50, true)
	before := mustGet(t, svcA, "a.flv")
	if before == nil {
		t.Fatal("a.flv missing before reopen")
	}
	stopA()

	svcB, _ := startService(t, testConfig(dir, 30), nil)
	got := mustGet(t, svcB, "a.flv")
	if got == nil {
		t.Fatal("a.flv missing after reopen")
	}
	if got.Path != "a.flv" || got.PositionSec != 12.5 || got.DurationSec != 100 || got.UpdatedAtMs != before.UpdatedAtMs {
		t.Fatalf("reloaded progress = %+v, want %+v", got, before)
	}
	if got := mustGet(t, svcB, "b.flv"); got == nil || got.PositionSec != 3 {
		t.Fatalf("reloaded b.flv = %+v", got)
	}
}

func TestConfigStoreTakesEffectImmediately(t *testing.T) {
	configDir := t.TempDir()
	configPath := filepath.Join(configDir, "config.json")
	secretsPath := filepath.Join(configDir, "secrets.json")
	if err := os.WriteFile(configPath, []byte(`{"PLAYBACK_PROGRESS_MAX_ENTRIES":"2"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	store, err := configfile.LoadStore(configfile.Options{ConfigPath: configPath, SecretsPath: secretsPath})
	if err != nil {
		t.Fatalf("LoadStore: %v", err)
	}
	// The store value wins over the process config field.
	cfg := testConfig(t.TempDir(), 99)
	svc, _ := startService(t, cfg, store)
	advance := useClock(svc, time.UnixMilli(1000))

	mustPut(t, svc, "a.flv", 1, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "b.flv", 2, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "c.flv", 3, 100, true) // capacity 2 -> evicts a
	if mustGet(t, svc, "a.flv") != nil {
		t.Fatal("store capacity 2 not applied")
	}
	if mustGet(t, svc, "b.flv") == nil || mustGet(t, svc, "c.flv") == nil {
		t.Fatal("store capacity 2 evicted too much")
	}

	// Raising the capacity applies on the next write without restart.
	if err := store.SetConfig(map[string]string{MaxEntriesKey: "3"}, nil); err != nil {
		t.Fatalf("SetConfig: %v", err)
	}
	advance(time.Millisecond)
	mustPut(t, svc, "d.flv", 4, 100, true)
	for _, path := range []string{"b.flv", "c.flv", "d.flv"} {
		if mustGet(t, svc, path) == nil {
			t.Fatalf("record %s missing after raising capacity", path)
		}
	}

	// 0 disables memory immediately.
	if err := store.SetConfig(map[string]string{MaxEntriesKey: "0"}, nil); err != nil {
		t.Fatalf("SetConfig 0: %v", err)
	}
	saved, err := svc.Put("e.flv", 5, 100)
	if err != nil || saved {
		t.Fatalf("Put with store capacity 0 = (%v, %v), want (false, nil)", saved, err)
	}
	if got := mustGet(t, svc, "d.flv"); got != nil {
		t.Fatalf("Get with store capacity 0 = %+v, want nil", got)
	}

	// Lowering the capacity below the stored count trims on the next write.
	if err := store.SetConfig(map[string]string{MaxEntriesKey: "1"}, nil); err != nil {
		t.Fatalf("SetConfig 1: %v", err)
	}
	advance(time.Millisecond)
	mustPut(t, svc, "f.flv", 6, 100, true)
	if mustGet(t, svc, "f.flv") == nil {
		t.Fatal("newest record f missing")
	}
	for _, path := range []string{"b.flv", "c.flv", "d.flv"} {
		if mustGet(t, svc, path) != nil {
			t.Fatalf("record %s should be evicted by capacity 1", path)
		}
	}
}

func TestConfigFallbackWithoutStore(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 2), nil)
	advance := useClock(svc, time.UnixMilli(1000))

	mustPut(t, svc, "a.flv", 1, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "b.flv", 2, 100, true)
	advance(time.Millisecond)
	mustPut(t, svc, "c.flv", 3, 100, true)
	if mustGet(t, svc, "a.flv") != nil {
		t.Fatal("config field capacity 2 not applied")
	}
	if mustGet(t, svc, "b.flv") == nil || mustGet(t, svc, "c.flv") == nil {
		t.Fatal("unexpected eviction with config capacity 2")
	}
}

func TestPlaybackProgressMaxEntriesFrom(t *testing.T) {
	if got := config.PlaybackProgressMaxEntriesFrom(nil); got != config.DefaultPlaybackProgressMaxEntries {
		t.Fatalf("nil config = %d", got)
	}
	tests := []struct {
		value int
		want  int
	}{
		{0, 0},
		{1, 1},
		{30, 30},
		{1000, 1000},
		{-1, config.DefaultPlaybackProgressMaxEntries},
		{1001, config.DefaultPlaybackProgressMaxEntries},
	}
	for _, tt := range tests {
		cfg := &config.Config{PlaybackProgressMaxEntries: tt.value}
		if got := config.PlaybackProgressMaxEntriesFrom(cfg); got != tt.want {
			t.Errorf("PlaybackProgressMaxEntriesFrom(%d) = %d, want %d", tt.value, got, tt.want)
		}
	}
}

func TestInvalidInput(t *testing.T) {
	svc, _ := startService(t, testConfig(t.TempDir(), 30), nil)

	badPaths := []string{
		"",
		"/etc/passwd",
		"../escape.flv",
		"a/../../b.flv",
		"a\x00b.flv",
		strings.Repeat("a", 1025),
		".",
	}
	for _, path := range badPaths {
		if saved, err := svc.Put(path, 1, 10); !errors.Is(err, ErrInvalidPath) || saved {
			t.Errorf("Put(%q) = (%v, %v), want ErrInvalidPath", path, saved, err)
		}
		if _, err := svc.Get(path); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Get(%q) error = %v, want ErrInvalidPath", path, err)
		}
		if err := svc.Delete(path); !errors.Is(err, ErrInvalidPath) {
			t.Errorf("Delete(%q) error = %v, want ErrInvalidPath", path, err)
		}
		if !IsValidationError(ErrInvalidPath) {
			t.Error("ErrInvalidPath must be a validation error")
		}
	}

	badValues := []float64{math.NaN(), math.Inf(1), math.Inf(-1), -0.1}
	for _, value := range badValues {
		if saved, err := svc.Put("a.flv", value, 10); !errors.Is(err, ErrInvalidPosition) || saved {
			t.Errorf("Put position %v = (%v, %v), want ErrInvalidPosition", value, saved, err)
		}
		if saved, err := svc.Put("a.flv", 1, value); !errors.Is(err, ErrInvalidDuration) || saved {
			t.Errorf("Put duration %v = (%v, %v), want ErrInvalidDuration", value, saved, err)
		}
	}
	if !IsValidationError(ErrInvalidPosition) || !IsValidationError(ErrInvalidDuration) {
		t.Error("position/duration errors must be validation errors")
	}
	if IsValidationError(errors.New("other")) {
		t.Error("unrelated error reported as validation error")
	}

	// None of the rejected inputs created a record.
	if got := mustGet(t, svc, "a.flv"); got != nil {
		t.Fatalf("invalid input stored a record: %+v", got)
	}

	// Valid boundary inputs are accepted.
	if saved, err := svc.Put(strings.Repeat("a", 1024), 0, 0); err != nil || !saved {
		t.Fatalf("1024-byte path boundary = (%v, %v), want (true, nil)", saved, err)
	}
}
