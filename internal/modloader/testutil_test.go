package modloader

import (
	"archive/zip"
	"bytes"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

func readFixture(t *testing.T, parts ...string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(append([]string{"testdata"}, parts...)...))
	if err != nil {
		t.Fatalf("read fixture %v: %v", parts, err)
	}
	return data
}

func makeZipBytes(t *testing.T, entries map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatalf("create zip entry %s: %v", name, err)
		}
		if _, err := w.Write(entries[name]); err != nil {
			t.Fatalf("write zip entry %s: %v", name, err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatalf("close zip: %v", err)
	}
	return buf.Bytes()
}

// installerFromFixture builds an installer archive from the JSON manifests in
// testdata/<dir> plus optional extra entries (for the legacy embedded jars).
func installerFromFixture(t *testing.T, dir string, extra map[string][]byte) []byte {
	t.Helper()
	entries := map[string][]byte{}
	for _, name := range []string{"install_profile.json", "version.json"} {
		path := filepath.Join(append([]string{"testdata"}, append(splitSlash(dir), name)...)...)
		data, err := os.ReadFile(path)
		if err == nil {
			entries[name] = data
			continue
		}
		if !os.IsNotExist(err) {
			t.Fatalf("read fixture %s/%s: %v", dir, name, err)
		}
	}
	for name, data := range extra {
		entries[name] = data
	}
	return makeZipBytes(t, entries)
}

func splitSlash(s string) []string {
	var out []string
	start := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '/' {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}

func descriptorFile(t *testing.T, d SeedDescriptor, url string) File {
	t.Helper()
	for _, f := range d.Files {
		if f.URL == url {
			return f
		}
	}
	t.Fatalf("descriptor %s has no file %s", d.Name, url)
	return File{}
}

func assertSortedUnique(t *testing.T, d SeedDescriptor) {
	t.Helper()
	seenURL := map[string]bool{}
	seenSHA1 := map[string]bool{}
	var total int64
	for i, f := range d.Files {
		if i > 0 && compareFile(d.Files[i-1], f) >= 0 {
			t.Fatalf("files not sorted/unique at %d: %v >= %v", i, d.Files[i-1].Path, f.Path)
		}
		if seenURL[f.URL] {
			t.Fatalf("duplicate URL %s", f.URL)
		}
		seenURL[f.URL] = true
		if f.SHA1 != "" {
			if seenSHA1[f.SHA1] {
				t.Fatalf("duplicate SHA-1 %s", f.SHA1)
			}
			seenSHA1[f.SHA1] = true
		}
		if !f.SizeKnown && f.Size != 0 {
			t.Fatalf("file %s has size %d but SizeKnown false", f.URL, f.Size)
		}
		if f.SizeKnown {
			total += f.Size
		}
	}
	_ = total
}
