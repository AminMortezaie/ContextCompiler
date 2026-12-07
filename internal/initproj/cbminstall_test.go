package initproj

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
)

func fakeCBMArchive(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	for _, h := range []*tar.Header{
		{Name: "../evil/codebase-memory-mcp", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		{Name: "pkg/codebase-memory-mcp", Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg},
	} {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write(body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// fakeRelease serves archive as the pinned asset, pins pinHex for it, and
// counts requests. No test reaches the real GitHub release.
func fakeRelease(t *testing.T, archive []byte, pinHex string) *atomic.Int32 {
	t.Helper()
	asset, err := cbmAssetName()
	if err != nil {
		t.Skip(err)
	}
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if filepath.Base(r.URL.Path) != asset {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	oldBase, oldSum := cbmReleaseBase, cbmSHA256[asset]
	cbmReleaseBase, cbmSHA256[asset] = srv.URL, pinHex
	t.Cleanup(func() { cbmReleaseBase, cbmSHA256[asset] = oldBase, oldSum })
	return &hits
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestInstallCBM(t *testing.T) {
	body := []byte("#!/bin/sh\necho cbm\n")
	archive := fakeCBMArchive(t, body)
	hits := fakeRelease(t, archive, sha(archive))

	dir := t.TempDir()
	var wg sync.WaitGroup
	paths := make([]string, 2)
	errs := make([]error, 2)
	for i := range paths { // concurrent installs share the lock; one download
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			paths[i], errs[i] = installCBM(context.Background(), dir)
		}(i)
	}
	wg.Wait()
	want := cbmBinaryPath(dir)
	for i := range paths {
		if errs[i] != nil || paths[i] != want {
			t.Fatalf("install %d: %q, %v", i, paths[i], errs[i])
		}
	}
	if n := hits.Load(); n != 1 {
		t.Fatalf("downloads = %d, want 1", n)
	}
	if data, err := os.ReadFile(want); err != nil || !bytes.Equal(data, body) || !isCBM(want) {
		t.Fatalf("installed binary wrong: %q %v", data, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(want), ".*")); len(left) != 0 {
		t.Fatalf("temp/lock files left: %v", left)
	}
}

func TestInstallCBMBadChecksum(t *testing.T) {
	archive := fakeCBMArchive(t, []byte("#!/bin/sh\n"))
	fakeRelease(t, archive, sha([]byte("something else")))
	dir := t.TempDir()
	if _, err := installCBM(context.Background(), dir); err == nil {
		t.Fatal("expected checksum error")
	}
	if isCBM(cbmBinaryPath(dir)) {
		t.Fatal("binary installed after checksum failure")
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(cbmBinaryPath(dir)), ".*")); len(left) != 0 {
		t.Fatalf("temp/lock files left: %v", left)
	}
}

func TestResolveCBMBin(t *testing.T) {
	binDir := isolateCBMLookup(t)
	archive := fakeCBMArchive(t, []byte("#!/bin/sh\n"))
	hits := fakeRelease(t, archive, sha(archive))
	ctx := context.Background()

	if p := resolveCBMBin(ctx, Options{}); p != "" || hits.Load() != 0 {
		t.Fatalf("not found, no opt-in: got %q, %d downloads", p, hits.Load())
	}

	t.Chdir(t.TempDir()) // a cwd third_party binary must never be used
	writeExe(t, cbmBinaryPath("."))
	if p := findCBM(); p != "" {
		t.Fatalf("cwd binary picked up: %q", p)
	}

	t.Setenv(cbmAutoDownloadEnv, "yes")
	cache, err := cbmCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if p := resolveCBMBin(ctx, Options{}); p != cbmBinaryPath(cache) || hits.Load() != 1 {
		t.Fatalf("opt-in download: got %q, %d downloads", p, hits.Load())
	}
	if p := findCBM(); p != cbmBinaryPath(cache) {
		t.Fatalf("user cache install not found: %q", p)
	}

	onPath := filepath.Join(binDir, "codebase-memory-mcp")
	writeExe(t, onPath)
	if p := resolveCBMBin(ctx, Options{}); p != onPath {
		t.Fatalf("PATH should beat the cache: %q", p)
	}
	t.Setenv("CC_CBM_BIN", "/env/cbm")
	if p := resolveCBMBin(ctx, Options{}); p != "/env/cbm" {
		t.Fatalf("env should beat lookup: %q", p)
	}
	if p := resolveCBMBin(ctx, Options{CBMBin: "/flag/cbm"}); p != "/flag/cbm" {
		t.Fatalf("flag should beat env: %q", p)
	}
	if p := resolveCBMBin(ctx, Options{NoCBM: true}); p != "" {
		t.Fatalf("-cbm \"\" should force built-in: %q", p)
	}
	t.Setenv("CC_CBM_BIN", "")
	if p := resolveCBMBin(ctx, Options{}); p != "" {
		t.Fatalf("CC_CBM_BIN= should force built-in: %q", p)
	}
}

func TestRunEmptyRepoSkipsCBM(t *testing.T) {
	isolateCBMLookup(t)
	t.Setenv(cbmAutoDownloadEnv, "1")
	hits := fakeRelease(t, fakeCBMArchive(t, nil), "")
	opts := Options{Out: t.TempDir(), Log: t.TempDir() + "/log.jsonl", NoSummarize: true}
	if _, err := run(context.Background(), t.TempDir(), opts); err != nil {
		t.Fatal(err)
	}
	if _, err := run(context.Background(), filepath.Join(t.TempDir(), "missing"), opts); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 0 {
		t.Fatalf("downloads = %d, want 0", hits.Load())
	}
}
