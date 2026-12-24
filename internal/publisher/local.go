package publisher

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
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

// DeleteObject removes one object. A missing object is not an error, so pruning is idempotent.
func (l *LocalStorage) DeleteObject(_ context.Context, relPath string) error {
	fullPath := filepath.Join(l.rootDir, filepath.FromSlash(relPath))
	if err := os.Remove(fullPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("remove %s: %w", fullPath, err)
	}
	return nil
}

// ListObjects returns every regular file under relPrefix as a slash separated path relative to the
// storage root, so callers can compare it against the set of objects they intend to keep.
func (l *LocalStorage) ListObjects(_ context.Context, relPrefix string) ([]string, error) {
	root := filepath.Join(l.rootDir, filepath.FromSlash(relPrefix))
	var out []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(l.rootDir, p)
		if relErr != nil {
			return relErr
		}
		out = append(out, filepath.ToSlash(rel))
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("list %s: %w", root, err)
	}
	sort.Strings(out)
	return out, nil
}

// ListObjectsWithLastModified returns every regular file under relPrefix with its modification
// time. Pruning uses this to protect freshly uploaded torrents while another provider is still
// publishing its manifest.
func (l *LocalStorage) ListObjectsWithLastModified(_ context.Context, relPrefix string) (map[string]time.Time, error) {
	root := filepath.Join(l.rootDir, filepath.FromSlash(relPrefix))
	out := make(map[string]time.Time)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return fs.SkipAll
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		rel, relErr := filepath.Rel(l.rootDir, p)
		if relErr != nil {
			return relErr
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		out[filepath.ToSlash(rel)] = info.ModTime()
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("list %s: %w", root, err)
	}
	return out, nil
}
