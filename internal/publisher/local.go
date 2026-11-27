package publisher

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// LocalStorage writes `.torrent`, `latest.json`, and `latest.json.minisig` directly to a local directory
// for direct HTTP delivery (via built-in HTTP server or Nginx/Caddy).
type LocalStorage struct {
	name    string
	rootDir string
}

func NewLocalStorage(name, rootDir string) *LocalStorage {
	return &LocalStorage{
		name:    name,
		rootDir: rootDir,
	}
}

func (l *LocalStorage) Name() string {
	return l.name
}

func (l *LocalStorage) Exists(_ context.Context, relPath string) (bool, error) {
	fullPath := filepath.Join(l.rootDir, filepath.FromSlash(relPath))
	st, err := os.Stat(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !st.IsDir() && st.Size() > 0, nil
}

// GetObject reads an object back. It exists so the provider can compare the manifest that is
// actually live in a bucket with the revision recorded in state.json.
func (l *LocalStorage) GetObject(_ context.Context, relPath string) ([]byte, error) {
	fullPath := filepath.Join(l.rootDir, filepath.FromSlash(relPath))
	data, err := os.ReadFile(fullPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", fullPath, err)
	}
	return data, nil
}

func (l *LocalStorage) PutObject(_ context.Context, relPath string, data []byte, _ string) error {
	fullPath := filepath.Join(l.rootDir, filepath.FromSlash(relPath))
	if err := os.MkdirAll(filepath.Dir(fullPath), 0o755); err != nil {
		return fmt.Errorf("mkdir %s: %w", filepath.Dir(fullPath), err)
	}
	tmpPath := fmt.Sprintf("%s.tmp.%d", fullPath, time.Now().UnixNano())
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return fmt.Errorf("write %s: %w", tmpPath, err)
	}
	if err := os.Rename(tmpPath, fullPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("rename %s -> %s: %w", tmpPath, fullPath, err)
	}
	return nil
}
