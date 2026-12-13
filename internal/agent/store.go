package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

const keyStoreSchemaVersion = 1

type persistedKeyStore struct {
	Version int            `json:"version"`
	Keys    []persistedKey `json:"keys"`
}

// persistedKey stores ONLY the SHA-256 hash and metadata of an approved Agent
// key — NEVER the plaintext bearer token.
type persistedKey struct {
	KeyID       string     `json:"key_id"`
	RequestID   string     `json:"request_id,omitempty"`
	TokenHash   string     `json:"token_hash"`
	RoomName    string     `json:"room_name"`
	Label       string     `json:"label"`
	CreatedAt   time.Time  `json:"created_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
	TTLSeconds  int        `json:"ttl_seconds"`
	Sliding     bool       `json:"sliding"`
	AccessCount uint64     `json:"access_count"`
	LastUsedAt  *time.Time `json:"last_used_at,omitempty"`
}

type keyStore struct {
	mu   sync.Mutex
	path string
}

func newKeyStore(path string) (*keyStore, error) {
	if path == "" {
		return nil, nil
	}
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("cannot prepare agent key store directory: %w", err)
	}
	return &keyStore{path: cleanPath}, nil
}

// verifyWritable checks that the store directory accepts atomic temp-file
// creation without leaving behind any stray files.
func (s *keyStore) verifyWritable() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Dir(s.path)
	tmp, err := os.CreateTemp(dir, ".agent-keys-probe-*")
	if err != nil {
		return fmt.Errorf("agent key store directory is not writable: %w", err)
	}
	name := tmp.Name()
	_ = tmp.Close()
	if err := os.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot clean up agent key store write probe: %w", err)
	}
	return nil
}

// load reads and validates persisted keys from disk, pruning any keys that are
// already expired at now. If the store file does not exist, it returns an empty
// slice without error.
func (s *keyStore) load(now time.Time) ([]*keyRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot read persistent agent key store %q: %w", s.path, err)
	}

	var doc persistedKeyStore
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("persistent agent key store %q is invalid JSON: %w", s.path, err)
	}
	if doc.Version != keyStoreSchemaVersion {
		return nil, false, fmt.Errorf("persistent agent key store %q has unsupported version %d", s.path, doc.Version)
	}

	seenIDs := make(map[string]struct{}, len(doc.Keys))
	seenHashes := make(map[[sha256.Size]byte]struct{}, len(doc.Keys))
	loaded := make([]*keyRecord, 0, len(doc.Keys))
	pruned := false

	for i, item := range doc.Keys {
		if item.KeyID == "" {
			return nil, false, fmt.Errorf("persistent agent key store entry %d is missing key_id", i)
		}
		if item.RoomName == "" {
			return nil, false, fmt.Errorf("persistent agent key store entry %q is missing room_name", item.KeyID)
		}
		if item.TTLSeconds <= 0 || item.TTLSeconds > maxTTLSeconds {
			return nil, false, fmt.Errorf("persistent agent key store entry %q has invalid ttl_seconds %d", item.KeyID, item.TTLSeconds)
		}
		if item.CreatedAt.IsZero() || item.ExpiresAt.IsZero() {
			return nil, false, fmt.Errorf("persistent agent key store entry %q has missing timestamps", item.KeyID)
		}
		rawHash, err := hex.DecodeString(item.TokenHash)
		if err != nil || len(rawHash) != sha256.Size {
			return nil, false, fmt.Errorf("persistent agent key store entry %q has invalid token_hash", item.KeyID)
		}
		var hash [sha256.Size]byte
		copy(hash[:], rawHash)

		if _, dup := seenIDs[item.KeyID]; dup {
			return nil, false, fmt.Errorf("persistent agent key store has duplicate key_id %q", item.KeyID)
		}
		if _, dup := seenHashes[hash]; dup {
			return nil, false, fmt.Errorf("persistent agent key store has duplicate token_hash for key %q", item.KeyID)
		}
		seenIDs[item.KeyID] = struct{}{}
		seenHashes[hash] = struct{}{}

		expiresAt := item.ExpiresAt.UTC()
		if !expiresAt.After(now) {
			pruned = true
			continue
		}

		var lastUsed *time.Time
		if item.LastUsedAt != nil {
			ts := item.LastUsedAt.UTC()
			lastUsed = &ts
		}
		loaded = append(loaded, &keyRecord{
			metadata: KeyMetadata{
				KeyID:       item.KeyID,
				RequestID:   item.RequestID,
				RoomName:    item.RoomName,
				Label:       item.Label,
				CreatedAt:   item.CreatedAt.UTC(),
				ExpiresAt:   expiresAt,
				TTLSeconds:  item.TTLSeconds,
				Sliding:     item.Sliding,
				AccessCount: item.AccessCount,
				LastUsedAt:  lastUsed,
			},
			hash:     hash,
			sessions: make(map[*session]struct{}),
		})
	}

	return loaded, pruned, nil
}

// save atomically writes the full key snapshot to disk with 0600 permissions.
func (s *keyStore) save(records []persistedKey) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("cannot prepare agent key store directory: %w", err)
	}

	snapshot := make([]persistedKey, len(records))
	copy(snapshot, records)
	sort.Slice(snapshot, func(i, j int) bool {
		if !snapshot[i].CreatedAt.Equal(snapshot[j].CreatedAt) {
			return snapshot[i].CreatedAt.Before(snapshot[j].CreatedAt)
		}
		return snapshot[i].KeyID < snapshot[j].KeyID
	})

	data, err := json.MarshalIndent(persistedKeyStore{
		Version: keyStoreSchemaVersion,
		Keys:    snapshot,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode persistent agent key store: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".agent-keys-*.tmp")
	if err != nil {
		return fmt.Errorf("cannot create temporary agent key store file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot chmod temporary agent key store file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot write temporary agent key store file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot sync temporary agent key store file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot close temporary agent key store file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("cannot atomically replace persistent agent key store: %w", err)
	}
	cleanup = false

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func toPersistedKeys(byID map[string]*keyRecord) []persistedKey {
	keys := make([]persistedKey, 0, len(byID))
	for _, record := range byID {
		var lastUsed *time.Time
		if record.metadata.LastUsedAt != nil {
			ts := record.metadata.LastUsedAt.UTC()
			lastUsed = &ts
		}
		keys = append(keys, persistedKey{
			KeyID:       record.metadata.KeyID,
			RequestID:   record.metadata.RequestID,
			TokenHash:   hex.EncodeToString(record.hash[:]),
			RoomName:    record.metadata.RoomName,
			Label:       record.metadata.Label,
			CreatedAt:   record.metadata.CreatedAt.UTC(),
			ExpiresAt:   record.metadata.ExpiresAt.UTC(),
			TTLSeconds:  record.metadata.TTLSeconds,
			Sliding:     record.metadata.Sliding,
			AccessCount: record.metadata.AccessCount,
			LastUsedAt:  lastUsed,
		})
	}
	return keys
}
