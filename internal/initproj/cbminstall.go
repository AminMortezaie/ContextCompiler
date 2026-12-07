package initproj

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

const cbmVersion = "v0.12.1"

// cbmReleaseBase is the download root for the pinned release; tests override it.
var cbmReleaseBase = "https://github.com/DeusData/codebase-memory-mcp/releases/download/" + cbmVersion

func cbmAssetName() (string, error) {
	arch := runtime.GOARCH
	switch arch {
	case "amd64", "arm64":
	default:
		return "", fmt.Errorf("unsupported arch: %s", arch)
	}
	switch runtime.GOOS {
	case "linux":
		return fmt.Sprintf("codebase-memory-mcp-linux-%s-portable.tar.gz", arch), nil
	case "darwin":
		return fmt.Sprintf("codebase-memory-mcp-darwin-%s.tar.gz", arch), nil
	default:
		return "", fmt.Errorf("unsupported OS: %s (need linux or darwin)", runtime.GOOS)
	}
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

func cbmInstallRoot() (string, error) {
	if exe, err := os.Executable(); err == nil {
		dir := filepath.Dir(exe)
		if dirWritable(dir) {
			return dir, nil
		}
	}
	return cbmCacheDir()
}

func dirWritable(dir string) bool {
	f, err := os.CreateTemp(dir, ".cc-write-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func checksumLine(checksums []byte, asset string) (string, error) {
	suffix := "  " + asset
	for _, line := range strings.Split(string(checksums), "\n") {
		line = strings.TrimRight(line, "\r")
		if strings.HasSuffix(line, suffix) {
			hash := strings.TrimSpace(strings.TrimSuffix(line, suffix))
			if hash == "" {
				break
			}
			return hash, nil
		}
	}
	return "", fmt.Errorf("no checksum for %s in %s checksums.txt", asset, cbmVersion)
}

// installCBM downloads the pinned release asset into dir/third_party/... and
// returns the path to the executable.
func installCBM(ctx context.Context, dir string) (string, error) {
	asset, err := cbmAssetName()
	if err != nil {
		return "", err
	}
	client := &http.Client{}
	download := func(url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("HTTP %s", resp.Status)
		}
		return io.ReadAll(resp.Body)
	}

	assetURL := strings.TrimRight(cbmReleaseBase, "/") + "/" + asset
	archive, err := download(assetURL)
	if err != nil {
		return "", err
	}
	checksums, err := download(strings.TrimRight(cbmReleaseBase, "/") + "/checksums.txt")
	if err != nil {
		return "", err
	}
	wantHash, err := checksumLine(checksums, asset)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(archive)
	if hex.EncodeToString(sum[:]) != wantHash {
		return "", fmt.Errorf("checksum mismatch for %s", asset)
	}

	binary, err := extractCBMBinary(archive)
	if err != nil {
		return "", err
	}

	destDir := filepath.Join(dir, "third_party", "codebase-memory-mcp")
	if err := os.MkdirAll(destDir, 0o755); err != nil {
		return "", err
	}
	dest := cbmBinaryPath(dir)
	tmp, err := os.CreateTemp(destDir, "codebase-memory-mcp-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			_ = os.Remove(tmpName)
		}
	}()
	if _, err := tmp.Write(binary); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o755); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, dest); err != nil {
		return "", err
	}
	ok = true
	return dest, nil
}

func extractCBMBinary(archive []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	tr := tar.NewReader(zr)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg || filepath.Base(hdr.Name) != "codebase-memory-mcp" {
			continue
		}
		return io.ReadAll(tr)
	}
	return nil, fmt.Errorf("archive has no codebase-memory-mcp binary")
}

func resolveCBMBin(ctx context.Context, flagVal string, flagSet bool) string {
	if _, ok := os.LookupEnv("CC_CBM_BIN"); ok {
		return os.Getenv("CC_CBM_BIN")
	}
	if flagSet {
		return flagVal
	}
	if p := findCBM(); p != "" {
		return p
	}
	if os.Getenv("CC_CBM_NO_DOWNLOAD") == "1" {
		return ""
	}
	root, err := cbmInstallRoot()
	if err != nil {
		fmt.Fprintf(os.Stderr, "cc init: codebase-memory-mcp download failed (%v); using built-in import graph\n", err)
		return ""
	}
	fmt.Fprintf(os.Stderr, "cc init: downloading codebase-memory-mcp v0.12.1 (~300 MB) ...\n")
	p, err := installCBM(ctx, root)
	if err != nil {
		fmt.Fprintf(os.Stderr, "cc init: codebase-memory-mcp download failed (%v); using built-in import graph\n", err)
		return ""
	}
	return p
}
