package server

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

const adminSessionStoreVersion = 1

type persistedAdminSessionStore struct {
	Version  int                     `json:"version"`
	Sessions []persistedAdminSession `json:"sessions"`
}

// persistedAdminSession stores ONLY the SHA-256 hash and metadata of an Owner
// session cookie — NEVER the plaintext session token.
type persistedAdminSession struct {
	TokenHash string    `json:"token_hash"`
	Username  string    `json:"username"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type adminSession struct {
	username  string
	createdAt time.Time
	expiresAt time.Time
}

type adminSessionStore struct {
	mu   sync.Mutex
	path string
}

func newAdminSessionStore(path string) (*adminSessionStore, error) {
	if path == "" {
		return nil, nil
	}
	cleanPath := filepath.Clean(path)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("cannot prepare admin session store directory: %w", err)
	}
	return &adminSessionStore{path: cleanPath}, nil
}

func (s *adminSessionStore) load(now time.Time, expectedUsername string) (map[[sha256.Size]byte]adminSession, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sessions := make(map[[sha256.Size]byte]adminSession)
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return sessions, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("cannot read persistent admin session store %q: %w", s.path, err)
	}

	var doc persistedAdminSessionStore
	if err := json.Unmarshal(data, &doc); err != nil {
		return nil, false, fmt.Errorf("persistent admin session store %q is invalid JSON: %w", s.path, err)
	}
	if doc.Version != adminSessionStoreVersion {
		return nil, false, fmt.Errorf("persistent admin session store %q has unsupported version %d", s.path, doc.Version)
	}

	pruned := false
	for _, item := range doc.Sessions {
		rawHash, err := hex.DecodeString(item.TokenHash)
		if err != nil || len(rawHash) != sha256.Size {
			pruned = true
			continue
		}
		if item.Username == "" || item.CreatedAt.IsZero() || item.ExpiresAt.IsZero() {
			pruned = true
			continue
		}
		if expectedUsername != "" && item.Username != expectedUsername {
			pruned = true
			continue
		}
		expiresAt := item.ExpiresAt.UTC()
		if !expiresAt.After(now) {
			pruned = true
			continue
		}
		var key [sha256.Size]byte
		copy(key[:], rawHash)
		sessions[key] = adminSession{
			username:  item.Username,
			createdAt: item.CreatedAt.UTC(),
			expiresAt: expiresAt,
		}
	}

	return sessions, pruned, nil
}

// save atomically writes the full Owner session hash snapshot with 0600 permissions.
func (s *adminSessionStore) save(records []persistedAdminSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("cannot prepare admin session store directory: %w", err)
	}

	snapshot := make([]persistedAdminSession, len(records))
	copy(snapshot, records)
	sort.Slice(snapshot, func(i, j int) bool {
		if !snapshot[i].CreatedAt.Equal(snapshot[j].CreatedAt) {
			return snapshot[i].CreatedAt.Before(snapshot[j].CreatedAt)
		}
		return snapshot[i].TokenHash < snapshot[j].TokenHash
	})

	data, err := json.MarshalIndent(persistedAdminSessionStore{
		Version:  adminSessionStoreVersion,
		Sessions: snapshot,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("cannot encode persistent admin session store: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".admin-sessions-*.tmp")
	if err != nil {
		return fmt.Errorf("cannot create temporary admin session store file: %w", err)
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
		return fmt.Errorf("cannot chmod temporary admin session store file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot write temporary admin session store file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("cannot sync temporary admin session store file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("cannot close temporary admin session store file: %w", err)
	}
	if err := os.Rename(tmpName, s.path); err != nil {
		return fmt.Errorf("cannot atomically replace persistent admin session store: %w", err)
	}
	cleanup = false

	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}

func toPersistedAdminSessions(sessions map[[sha256.Size]byte]adminSession) []persistedAdminSession {
	records := make([]persistedAdminSession, 0, len(sessions))
	for hash, sess := range sessions {
		records = append(records, persistedAdminSession{
			TokenHash: hex.EncodeToString(hash[:]),
			Username:  sess.username,
			CreatedAt: sess.createdAt.UTC(),
			ExpiresAt: sess.expiresAt.UTC(),
		})
	}
	return records
}
