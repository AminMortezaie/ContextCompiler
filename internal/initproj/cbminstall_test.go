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
	"testing"
)

func fakeCBMArchive(t *testing.T, body []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	gw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gw)
	hdr := &tar.Header{
		Name:     "codebase-memory-mcp",
		Mode:     0o755,
		Size:     int64(len(body)),
		Typeflag: tar.TypeReg,
	}
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(body); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func cbmTestServer(t *testing.T, archive []byte, checksumHex string) *httptest.Server {
	t.Helper()
	asset, err := cbmAssetName()
	if err != nil {
		t.Skip(err)
	}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch filepath.Base(r.URL.Path) {
		case "checksums.txt":
			_, _ = w.Write([]byte(checksumHex + "  " + asset + "\n"))
		case asset:
			_, _ = w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestInstallCBM(t *testing.T) {
	body := []byte("#!/bin/sh\necho cbm\n")
	archive := fakeCBMArchive(t, body)
	sum := sha256.Sum256(archive)
	srv := cbmTestServer(t, archive, hex.EncodeToString(sum[:]))
	defer srv.Close()

	old := cbmReleaseBase
	cbmReleaseBase = srv.URL
	t.Cleanup(func() { cbmReleaseBase = old })

	dir := t.TempDir()
	got, err := installCBM(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	want := cbmBinaryPath(dir)
	if got != want {
		t.Fatalf("path = %q, want %q", got, want)
	}
	if !isCBM(got) {
		t.Fatalf("not executable at %s", got)
	}
	data, err := os.ReadFile(got)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, body) {
		t.Fatalf("binary content mismatch")
	}
}

func TestInstallCBMBadChecksum(t *testing.T) {
	body := []byte("#!/bin/sh\n")
	archive := fakeCBMArchive(t, body)
	srv := cbmTestServer(t, archive, "0000000000000000000000000000000000000000000000000000000000000000")
	defer srv.Close()

	old := cbmReleaseBase
	cbmReleaseBase = srv.URL
	t.Cleanup(func() { cbmReleaseBase = old })

	dir := t.TempDir()
	_, err := installCBM(context.Background(), dir)
	if err == nil {
		t.Fatal("expected checksum error")
	}
	if isCBM(cbmBinaryPath(dir)) {
		t.Fatalf("binary should not be installed after checksum failure")
	}
}

func TestRunAutoDownloadFails(t *testing.T) {
	isolateCBMLookup(t)
	t.Setenv("CC_CBM_NO_DOWNLOAD", "1")
	os.Unsetenv("CC_CBM_BIN")

	opts := Options{
		Out:         t.TempDir(),
		Log:         t.TempDir() + "/log.jsonl",
		NoSummarize: true,
		CBMBin:      resolveCBMBin(context.Background(), "", false),
	}
	if opts.CBMBin != "" {
		t.Fatalf("expected empty cbm with NO_DOWNLOAD, got %q", opts.CBMBin)
	}

	t.Setenv("CC_CBM_NO_DOWNLOAD", "")
	os.Unsetenv("CC_CBM_BIN")
	isolateCBMLookup(t)
	old := cbmReleaseBase
	cbmReleaseBase = "http://127.0.0.1:1"
	t.Cleanup(func() { cbmReleaseBase = old })

	opts.CBMBin = resolveCBMBin(context.Background(), "", false)
	if opts.CBMBin != "" {
		t.Fatalf("expected fallback empty cbm, got %q", opts.CBMBin)
	}
	st, err := run(context.Background(), "testdata/repo1", opts)
	if err != nil {
		t.Fatal(err)
	}
	if st.graphBackend != "internal" {
		t.Fatalf("graph_backend = %q, want internal", st.graphBackend)
	}
	cf, err := ReadContext(filepath.Join(opts.Out, "context.json"))
	if err != nil {
		t.Fatal(err)
	}
	if cf.GraphBackend != "internal" {
		t.Fatalf("context graph_backend = %q, want internal", cf.GraphBackend)
	}
}
