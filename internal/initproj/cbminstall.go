package initproj

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
)

const cbmVersion = "v0.12.1"

// cbmSHA256 pins the release archives of cbmVersion. To update: bump
// cbmVersion, then copy the four lines from the release's checksums.txt:
// curl -fsSL <cbmReleaseBase>/checksums.txt | grep -E 'mcp-(linux-.*-portable|darwin-[a-z0-9]+)\.tar\.gz$'
var cbmSHA256 = map[string]string{
	"codebase-memory-mcp-darwin-amd64.tar.gz":         "ca6e64397a8ae80cec898a8205a6aa16750ac798acc05a0c3ed983837944a581",
	"codebase-memory-mcp-darwin-arm64.tar.gz":         "9bfcbe38414b47969a3e1d1c1999f5357409387c86fa3d24221b5458267660d2",
	"codebase-memory-mcp-linux-amd64-portable.tar.gz": "8c3d0341064301e78ecc84cf7348d4e2c6562a0f57448243ea560aaa34de36c1",
	"codebase-memory-mcp-linux-arm64-portable.tar.gz": "ed0f1f548cd79b121c401c2e9f7841c189a001af26d3768368088c24f6a53533",
}

// cbmReleaseBase is the download root for the pinned release; tests override it.
var cbmReleaseBase = "https://github.com/DeusData/codebase-memory-mcp/releases/download/" + cbmVersion

const (
	cbmMaxBytes        = 512 << 20 // cap for both the archive and the extracted binary
	cbmInstallTimeout  = 10 * time.Minute
	cbmLockStaleAfter  = 15 * time.Minute
	cbmAutoDownloadEnv = "CC_CBM_AUTO_DOWNLOAD"
)

func cbmAssetName() (string, error) {
	var asset string
	switch runtime.GOOS {
	case "linux":
		asset = fmt.Sprintf("codebase-memory-mcp-linux-%s-portable.tar.gz", runtime.GOARCH)
	case "darwin":
		asset = fmt.Sprintf("codebase-memory-mcp-darwin-%s.tar.gz", runtime.GOARCH)
	}
	if _, ok := cbmSHA256[asset]; !ok {
		return "", fmt.Errorf("no codebase-memory-mcp %s build for %s/%s", cbmVersion, runtime.GOOS, runtime.GOARCH)
	}
	return asset, nil
}

func cbmBinaryPath(root string) string {
	return filepath.Join(root, "third_party", "codebase-memory-mcp", "codebase-memory-mcp")
}

func cbmCacheDir() (string, error) {
	cache, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(cache, "contextcompiler"), nil
}

// cbmInstallRoot is the cc executable's dir when it already has third_party/
// (a source checkout), otherwise the user cache.
func cbmInstallRoot() (string, error) {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if fi, err := os.Stat(filepath.Join(dir, "third_party")); err == nil && fi.IsDir() {
			return dir, nil
		}
	}
	return cbmCacheDir()
}

// findCBM looks for the binary on PATH, then third_party/ next to the running
// cc executable, then the user cache install. The current directory is never
// searched: running cc inside an untrusted checkout must not execute its files.
func findCBM() string {
	if p, err := exec.LookPath("codebase-memory-mcp"); err == nil {
		return p
	}
	if exe, err := os.Executable(); err == nil {
		if p := cbmBinaryPath(filepath.Dir(exe)); isCBM(p) {
			return p
		}
	}
	if cache, err := cbmCacheDir(); err == nil {
		if p := cbmBinaryPath(cache); isCBM(p) {
			return p
		}
	}
	return ""
}

func isCBM(p string) bool {
	fi, err := os.Stat(p)
	return err == nil && !fi.IsDir() && fi.Mode()&0o111 != 0
}

func truthy(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	}
	return false
}

// resolveCBMBin picks the codebase-memory-mcp binary for one init run; ""
// means the built-in parser. Order: -cbm flag, CC_CBM_BIN, lookup, opt-in
// download.
func resolveCBMBin(ctx context.Context, opts Options) string {
	if opts.NoCBM {
		return ""
	}
	if opts.CBMBin != "" {
		return opts.CBMBin
	}
	if v, ok := os.LookupEnv("CC_CBM_BIN"); ok {
		return v
	}
	if p := findCBM(); p != "" {
		return p
	}
	if !truthy(os.Getenv(cbmAutoDownloadEnv)) {
		fmt.Fprintf(os.Stderr, "cc init: codebase-memory-mcp not found; using built-in import graph (run `cc install-cbm` or set %s=1)\n", cbmAutoDownloadEnv)
		return ""
	}
	root, err := cbmInstallRoot()
	if err == nil {
		fmt.Fprintf(os.Stderr, "cc init: downloading codebase-memory-mcp %s ...\n", cbmVersion)
		var p string
		if p, err = installCBM(ctx, root); err == nil {
			return p
		}
	}
	fmt.Fprintf(os.Stderr, "cc init: codebase-memory-mcp download failed (%v); using built-in import graph\n", err)
	return ""
}

// installCBM downloads the pinned release asset into root/third_party/... and
// returns the path to the executable. Concurrent installs serialize on a lock
// file; the binary appears atomically via rename.
func installCBM(ctx context.Context, root string) (string, error) {
	asset, err := cbmAssetName()
	if err != nil {
		return "", err
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, cbmInstallTimeout)
	defer cancel()

	dest := cbmBinaryPath(root)
	destDir := filepath.Dir(dest)
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	unlock, err := cbmLock(ctx, filepath.Join(destDir, ".install.lock"))
	if err != nil {
		return "", err
	}
	defer unlock()
	if isCBM(dest) {
		return dest, nil // another process finished while we waited
	}

	archive, err := os.CreateTemp(destDir, ".download-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := cbmDownload(ctx, strings.TrimRight(cbmReleaseBase, "/")+"/"+asset, archive, cbmSHA256[asset]); err != nil {
		return "", err
	}

	bin, err := os.CreateTemp(destDir, ".codebase-memory-mcp-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(bin.Name()) // no-op after the rename
	if err := extractCBMBinary(archive, bin); err != nil {
		bin.Close()
		return "", err
	}
	if err := bin.Chmod(0o755); err != nil {
		bin.Close()
		return "", err
	}
	if err := bin.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(bin.Name(), dest); err != nil {
		return "", err
	}
	return dest, nil
}

// cbmDownload streams url into f (capped) and checks it against wantHex.
func cbmDownload(ctx context.Context, url string, f *os.File, wantHex string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: cbmInstallTimeout}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %s", url, resp.Status)
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, cbmMaxBytes+1))
	if err != nil {
		return err
	}
	if n > cbmMaxBytes {
		return fmt.Errorf("download exceeds %d bytes", cbmMaxBytes)
	}
	if hex.EncodeToString(h.Sum(nil)) != wantHex {
		return fmt.Errorf("checksum mismatch for %s", filepath.Base(url))
	}
	return nil
}

// extractCBMBinary copies the codebase-memory-mcp entry of the tar.gz archive
// into out. Entry names are matched, never used as paths.
func extractCBMBinary(archive *os.File, out io.Writer) error {
	if _, err := archive.Seek(0, io.SeekStart); err != nil {
		return err
	}
	zr, err := gzip.NewReader(archive)
	if err != nil {
		return err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return errors.New("archive has no codebase-memory-mcp binary")
		}
		if err != nil {
			return err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "codebase-memory-mcp" {
			continue
		}
		if hdr.Size > cbmMaxBytes {
			return fmt.Errorf("binary exceeds %d bytes", cbmMaxBytes)
		}
		_, err = io.Copy(out, io.LimitReader(tr, cbmMaxBytes))
		return err
	}
}

// cbmLock takes an O_EXCL lock file, waiting while another install holds it.
// A lock older than cbmLockStaleAfter is treated as left by a killed process.
func cbmLock(ctx context.Context, path string) (func(), error) {
	for {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			f.Close()
			return func() { os.Remove(path) }, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, err
		}
		if fi, err := os.Stat(path); err == nil && time.Since(fi.ModTime()) > cbmLockStaleAfter {
			os.Remove(path)
			continue
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("waiting for install lock %s: %w", path, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}

// InstallCommand implements `cc install-cbm [root]`: download the pinned
// codebase-memory-mcp into root/third_party/codebase-memory-mcp/ (default: the
// cc checkout if it has third_party/, else the user cache).
func InstallCommand(args []string, stdout, stderr io.Writer) int {
	if len(args) > 1 || len(args) == 1 && strings.HasPrefix(args[0], "-") {
		fmt.Fprintln(stderr, "usage: cc install-cbm [root-dir]")
		return 2
	}
	root := ""
	if len(args) == 1 {
		root = args[0]
	} else {
		var err error
		if root, err = cbmInstallRoot(); err != nil {
			fmt.Fprintf(stderr, "cc install-cbm: %v\n", err)
			return 1
		}
	}
	fmt.Fprintf(stderr, "cc install-cbm: downloading codebase-memory-mcp %s ...\n", cbmVersion)
	p, err := installCBM(context.Background(), root)
	if err != nil {
		fmt.Fprintf(stderr, "cc install-cbm: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "cc install-cbm: installed %s\n", p)
	return 0
}
