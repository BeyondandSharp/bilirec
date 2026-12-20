// Package playprogress implements the server-side playback progress memory
// (docs/PLAN-PLAYBACK-PROGRESS.md §1.1, docs/INTERFACES.md §8.6).
//
// Progress is stored in DATABASE_DIR/playback_progress.db (bucket Progress),
// keyed by the normalized playback file path (relative to OUTPUT_DIR). The
// capacity is read from the effective configuration on every write, so config
// changes take effect immediately without a restart.
package playprogress

import (
	"encoding/json"
	"errors"
	"math"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bilirec/bilirec/internal/modules/config"
	"github.com/bilirec/bilirec/internal/modules/configfile"
	"github.com/bilirec/bilirec/pkg/db"
	"github.com/bilirec/bilirec/pkg/logger"
	"go.etcd.io/bbolt"
	"go.uber.org/fx"
)

var log = logger.Named("playprogress")

const (
	dbFile     = "playback_progress.db"
	bucketName = "Progress"
	// MaxEntriesKey is the configuration key controlling the capacity.
	MaxEntriesKey = "PLAYBACK_PROGRESS_MAX_ENTRIES"
	maxPathBytes  = 1024
)

var (
	// ErrInvalidPath marks a path that fails the relative-path validation rules.
	ErrInvalidPath = errors.New("path 无效：必须是非空相对路径（≤1024 字节、不含 NUL、不以 / 开头且不含 ..）")
	// ErrInvalidPosition marks a negative, NaN or infinite positionSec.
	ErrInvalidPosition = errors.New("positionSec 无效：必须是有限非负数")
	// ErrInvalidDuration marks a negative, NaN or infinite durationSec.
	ErrInvalidDuration = errors.New("durationSec 无效：必须是有限非负数")
)

// IsValidationError reports whether err is a caller input validation error
// (maps to HTTP 400).
func IsValidationError(err error) bool {
	return errors.Is(err, ErrInvalidPath) || errors.Is(err, ErrInvalidPosition) || errors.Is(err, ErrInvalidDuration)
}

// Progress is the stored playback progress for one recording file. The JSON
// shape is the frozen GET/PUT payload (docs/INTERFACES.md §8.6).
type Progress struct {
	Path        string  `json:"path"`
	PositionSec float64 `json:"positionSec"`
	DurationSec float64 `json:"durationSec"`
	UpdatedAtMs int64   `json:"updatedAtMs"`
}

// Service owns the playback progress database.
type Service struct {
	cfg   *config.Config
	store *configfile.Store

	mu     sync.RWMutex
	client *db.Client
	bucket *db.Bucket

	now func() time.Time
}

// NewService is the fx provider. It opens DATABASE_DIR/playback_progress.db on
// fx start and closes it on stop. When the database cannot be opened the error
// is logged and the service keeps working with progress memory disabled so the
// process still starts.
func NewService(lc fx.Lifecycle, cfg *config.Config, store *configfile.Store) *Service {
	s := &Service{cfg: cfg, store: store, now: time.Now}
	lc.Append(fx.StartStopHook(s.start, s.stop))
	return s
}

func (s *Service) start() error {
	if s.cfg == nil {
		log.Errorf("播放进度记忆：缺少配置，已关闭播放进度记忆")
		return nil
	}
	dbPath := filepath.Join(s.cfg.DatabaseDir, dbFile)
	client, err := db.Open(dbPath)
	if err != nil {
		log.Errorf("播放进度记忆：打开数据库 %s 失败，已关闭播放进度记忆：%v", dbPath, err)
		return nil
	}
	bucket, err := client.Bucket(bucketName)
	if err != nil {
		log.Errorf("播放进度记忆：打开 bucket %q 失败，已关闭播放进度记忆：%v", bucketName, err)
		_ = client.Close()
		return nil
	}
	s.mu.Lock()
	s.client = client
	s.bucket = bucket
	s.mu.Unlock()
	return nil
}

func (s *Service) stop() error {
	s.mu.Lock()
	client := s.client
	s.client = nil
	s.bucket = nil
	s.mu.Unlock()
	if client == nil {
		return nil
	}
	if err := client.Close(); err != nil {
		log.Warnf("播放进度记忆：关闭数据库失败：%v", err)
		return err
	}
	return nil
}

func (s *Service) currentBucket() *db.Bucket {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bucket
}

func (s *Service) nowTime() time.Time {
	if s.now != nil {
		return s.now()
	}
	return time.Now()
}

// maxEntries resolves the capacity. The configfile store (config.json > .env >
// system env) wins when present; otherwise the process config (env fallback)
// is used. 0 disables progress memory.
func (s *Service) maxEntries() int {
	if s.store != nil {
		raw, _ := s.store.EffectiveValue(MaxEntriesKey, strconv.Itoa(config.DefaultPlaybackProgressMaxEntries))
		value := strings.TrimSpace(raw)
		if parsed, err := strconv.Atoi(value); err == nil && parsed >= 0 && parsed <= config.MaxPlaybackProgressMaxEntries {
			return parsed
		}
		log.Warnf("播放进度记忆：%s=%q 无效，使用默认值 %d", MaxEntriesKey, raw, config.DefaultPlaybackProgressMaxEntries)
		return config.DefaultPlaybackProgressMaxEntries
	}
	return config.PlaybackProgressMaxEntriesFrom(s.cfg)
}

// NormalizePath validates a playback path and returns its canonical relative
// form (path.Clean). Rules (docs/PLAN-PLAYBACK-PROGRESS.md §1.1): non-empty, at
// most 1024 bytes, no NUL byte, and the cleaned path is not absolute and has no
// ".." segment.
func NormalizePath(raw string) (string, error) {
	if raw == "" || len(raw) > maxPathBytes || strings.IndexByte(raw, 0) >= 0 {
		return "", ErrInvalidPath
	}
	clean := path.Clean(raw)
	if clean == "." || strings.HasPrefix(clean, "/") {
		return "", ErrInvalidPath
	}
	for _, part := range strings.Split(clean, "/") {
		if part == ".." {
			return "", ErrInvalidPath
		}
	}
	return clean, nil
}

func validSeconds(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v >= 0
}

// isFinished implements the "watched" rule: durationSec > 0 and positionSec >=
// durationSec - max(1, min(10, durationSec*0.02)).
func isFinished(positionSec, durationSec float64) bool {
	if durationSec <= 0 {
		return false
	}
	margin := math.Max(1, math.Min(10, durationSec*0.02))
	return positionSec >= durationSec-margin
}

// Get returns the stored progress for rawPath. A missing record yields
// (nil, nil). While progress memory is disabled (capacity 0 or database
// unavailable) Get reports no record; stored records are kept and become
// visible again when memory is re-enabled.
func (s *Service) Get(rawPath string) (*Progress, error) {
	key, err := NormalizePath(rawPath)
	if err != nil {
		return nil, err
	}
	if s.maxEntries() <= 0 {
		return nil, nil
	}
	bucket := s.currentBucket()
	if bucket == nil {
		return nil, nil
	}
	var raw []byte
	if err := bucket.GetFunc([]byte(key), func(v []byte) error {
		raw = append([]byte(nil), v...)
		return nil
	}); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, nil
	}
	var progress Progress
	if err := json.Unmarshal(raw, &progress); err != nil {
		log.Warnf("播放进度记忆：忽略损坏的记录 %q：%v", key, err)
		return nil, nil
	}
	return &progress, nil
}

// Put stores progress for rawPath. It returns (false, nil) without error when
// the position counts as watched (the record is removed) or when progress
// memory is disabled (capacity 0 or database unavailable). Invalid input
// returns a validation error and changes nothing.
func (s *Service) Put(rawPath string, positionSec, durationSec float64) (bool, error) {
	key, err := NormalizePath(rawPath)
	if err != nil {
		return false, err
	}
	if !validSeconds(positionSec) {
		return false, ErrInvalidPosition
	}
	if !validSeconds(durationSec) {
		return false, ErrInvalidDuration
	}
	limit := s.maxEntries()
	bucket := s.currentBucket()
	if bucket == nil || limit <= 0 {
		return false, nil
	}
	if isFinished(positionSec, durationSec) {
		if err := bucket.Delete([]byte(key)); err != nil {
			return false, err
		}
		return false, nil
	}
	record := Progress{
		Path:        key,
		PositionSec: positionSec,
		DurationSec: durationSec,
		UpdatedAtMs: s.nowTime().UnixMilli(),
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return false, err
	}
	if err := bucket.Update(func(b *bbolt.Bucket) error {
		if err := b.Put([]byte(key), payload); err != nil {
			return err
		}
		return evictOverflow(b, key, limit)
	}); err != nil {
		return false, err
	}
	return true, nil
}

// Delete removes the record for rawPath. It is idempotent and still works
// while progress memory is disabled so stale records can be cleared.
func (s *Service) Delete(rawPath string) error {
	key, err := NormalizePath(rawPath)
	if err != nil {
		return err
	}
	bucket := s.currentBucket()
	if bucket == nil {
		return nil
	}
	return bucket.Delete([]byte(key))
}

type storedEntry struct {
	key       []byte
	updatedAt int64
}

// evictOverflow deletes the oldest entries (by updatedAtMs) until the bucket
// holds at most limit records. keepKey (the record just written) is never
// evicted; it is excluded before choosing victims. Records with unreadable
// timestamps are evicted first.
func evictOverflow(bucket *bbolt.Bucket, keepKey string, limit int) error {
	entries := make([]storedEntry, 0, 16)
	cursor := bucket.Cursor()
	for k, v := cursor.First(); k != nil; k, v = cursor.Next() {
		if string(k) == keepKey {
			continue
		}
		updatedAt := int64(math.MinInt64)
		var record Progress
		if err := json.Unmarshal(v, &record); err == nil && record.UpdatedAtMs != 0 {
			updatedAt = record.UpdatedAtMs
		}
		entries = append(entries, storedEntry{key: append([]byte(nil), k...), updatedAt: updatedAt})
	}
	overflow := len(entries) + 1 - limit
	if overflow <= 0 {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].updatedAt != entries[j].updatedAt {
			return entries[i].updatedAt < entries[j].updatedAt
		}
		return string(entries[i].key) < string(entries[j].key)
	})
	if overflow > len(entries) {
		overflow = len(entries)
	}
	for _, entry := range entries[:overflow] {
		if err := bucket.Delete(entry.key); err != nil {
			return err
		}
	}
	return nil
}
