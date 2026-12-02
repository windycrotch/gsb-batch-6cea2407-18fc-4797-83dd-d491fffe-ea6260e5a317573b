package hybrid

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"
)

// ErrNoCheckpoint is returned by a CheckpointStore when no checkpoint exists
// for a query.
var ErrNoCheckpoint = errors.New("hybrid: no checkpoint for query")

// Checkpoint records how far a query's historical backfill has progressed.
// NextBlock is the first block not yet covered by a fully committed shard.
type Checkpoint struct {
	QueryName   string    `json:"query_name"`
	StartBlock  uint64    `json:"start_block"`
	ShardBlocks uint64    `json:"shard_blocks"`
	NextBlock   uint64    `json:"next_block"`
	UpdatedAt   time.Time `json:"updated_at"`
}

// CheckpointStore persists per-query checkpoints so a restart can resume the
// failed/remaining shards instead of replaying the whole history.
type CheckpointStore interface {
	Load(ctx context.Context, queryName string) (*Checkpoint, error)
	Save(ctx context.Context, cp *Checkpoint) error
}

// MemoryCheckpointStore keeps checkpoints in process memory. It is useful for
// tests and for runs that do not want a state directory.
type MemoryCheckpointStore struct {
	mu   sync.Mutex
	data map[string]*Checkpoint
}

func NewMemoryCheckpointStore() *MemoryCheckpointStore {
	return &MemoryCheckpointStore{data: make(map[string]*Checkpoint)}
}

func (s *MemoryCheckpointStore) Load(_ context.Context, queryName string) (*Checkpoint, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp, ok := s.data[queryName]
	if !ok {
		return nil, ErrNoCheckpoint
	}
	clone := *cp
	return &clone, nil
}

func (s *MemoryCheckpointStore) Save(_ context.Context, cp *Checkpoint) error {
	if cp == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	clone := *cp
	s.data[cp.QueryName] = &clone
	return nil
}

var sanitizeRe = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

func checkpointFileName(queryName string) string {
	name := sanitizeRe.ReplaceAllString(queryName, "_")
	if name == "" {
		name = "query"
	}
	return name + ".checkpoint.json"
}

// FileCheckpointStore writes one JSON checkpoint per query into Dir. Writes
// are atomic (temp file + rename).
type FileCheckpointStore struct {
	dir string
	mu  sync.Mutex
}

func NewFileCheckpointStore(dir string) (*FileCheckpointStore, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	return &FileCheckpointStore{dir: dir}, nil
}

func (s *FileCheckpointStore) path(queryName string) string {
	return filepath.Join(s.dir, checkpointFileName(queryName))
}

func (s *FileCheckpointStore) Load(_ context.Context, queryName string) (*Checkpoint, error) {
	data, err := os.ReadFile(s.path(queryName))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNoCheckpoint
		}
		return nil, err
	}

	var cp Checkpoint
	if err := json.Unmarshal(data, &cp); err != nil {
		return nil, err
	}
	return &cp, nil
}

func (s *FileCheckpointStore) Save(_ context.Context, cp *Checkpoint) error {
	if cp == nil {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	cp.UpdatedAt = time.Now().UTC()
	data, err := json.MarshalIndent(cp, "", "  ")
	if err != nil {
		return err
	}

	path := s.path(cp.QueryName)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
