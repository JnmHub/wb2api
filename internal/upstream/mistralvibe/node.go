package mistralvibe

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const nodeVersion = "v22.24.0"

var dataDir string

// SetDataDir keeps private runtimes on the panel's persistent update volume.
// Call it once before starting the gateway.
func SetDataDir(dir string) {
	dataDir, _ = filepath.Abs(dir)
}

type nodeAsset struct {
	url, digest, member string
}

// Pinned from each distribution's SHASUMS256.txt, not fetched at install time.
func nodeRelease(target string) (nodeAsset, error) {
	const official = "https://nodejs.org/dist/" + nodeVersion + "/"
	const musl = "https://unofficial-builds.nodejs.org/download/release/" + nodeVersion + "/"
	base := official
	var platform, sum string
	switch target {
	case "windows/amd64":
		return nodeAsset{official + "win-x64/node.exe", "f691be7921d1e32d13307f3ed4ef16958d2ea36b69586c5a51043cbd220ca825", ""}, nil
	case "linux/amd64":
		platform, sum = "linux-x64", "041b90ba23e6cdf953295aa9eb437e4eba1e161eb492d52b63c1860ae428a463"
	case "linux/arm64":
		platform, sum = "linux-arm64", "c43161714546e5d65752727747aa2cec49248b03429bc26d406a8c1b097cee85"
	case "linux/amd64-musl":
		base, platform, sum = musl, "linux-x64-musl", "4dc8f91eccdc680afdffcd17c3bd4e4cbc87c3790e2d92973f4dbbe0de06c069"
	case "linux/arm64-musl":
		base, platform, sum = musl, "linux-arm64-musl", "60bb95ef0d6f6af7335841377060ff4a2f100450620fc06dd61b2578de506903"
	default:
		return nodeAsset{}, fmt.Errorf("install Node.js 22+ on PATH: no automatic installation for %s", target)
	}
	name := "node-" + nodeVersion + "-" + platform
	return nodeAsset{base + name + ".tar.gz", sum, name + "/bin/node"}, nil
}

func nodeReady(ctx context.Context, path string) bool {
	probe, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(probe, path, "--version").Output()
	if err != nil {
		return false
	}
	return supportedNodeVersion(string(out))
}

func supportedNodeVersion(version string) bool {
	major, _, ok := strings.Cut(strings.TrimPrefix(strings.TrimSpace(version), "v"), ".")
	n, err := strconv.Atoi(major)
	return ok && err == nil && n >= 22
}

func resolveNode(ctx context.Context) (string, error) {
	if path, err := exec.LookPath("node"); err == nil && nodeReady(ctx, path) {
		return path, nil
	}
	target := runtime.GOOS + "/" + runtime.GOARCH
	if runtime.GOOS == "linux" {
		if loaders, _ := filepath.Glob("/lib/ld-musl-*.so.1"); len(loaders) > 0 {
			target += "-musl"
		}
	}
	asset, err := nodeRelease(target)
	if err != nil {
		return "", err
	}
	root := dataDir
	if root == "" {
		cache, err := os.UserCacheDir()
		if err != nil {
			return "", err
		}
		root = filepath.Join(cache, "wb2api")
	}
	name := "node"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(root, ".runtimes", "node-"+nodeVersion+"-"+strings.ReplaceAll(target, "/", "-"), name)
	if nodeReady(ctx, path) {
		return path, nil
	}
	if err := installNode(ctx, asset, path); err != nil {
		return "", fmt.Errorf("install Node.js %s for %s: %w", nodeVersion, target, err)
	}
	return path, nil
}

func installNode(ctx context.Context, asset nodeAsset, path string) error {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	dir, err := os.MkdirTemp(filepath.Dir(path), ".install-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.url, nil)
	if err != nil {
		return err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("download %s: HTTP %d", asset.url, resp.StatusCode)
	}
	staged := filepath.Join(dir, filepath.Base(path))
	if err := unpackNode(resp.Body, asset, staged); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if !nodeReady(ctx, staged) {
		return fmt.Errorf("Node.js failed to start; check executable permissions and system libraries (musl requires libstdc++)")
	}
	if err := os.Rename(staged, path); err != nil && !nodeReady(ctx, path) {
		return err
	}
	return nil
}

func unpackNode(src io.Reader, asset nodeAsset, staged string) error {
	const maxDownload = 128 << 20
	file := staged
	if asset.member != "" {
		file = staged + ".tar.gz"
	}
	f, err := os.OpenFile(file, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, h), io.LimitReader(src, maxDownload+1))
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if n > maxDownload || fmt.Sprintf("%x", h.Sum(nil)) != asset.digest {
		return fmt.Errorf("Node.js SHA-256 mismatch or oversized download")
	}
	if asset.member == "" {
		return os.Chmod(staged, 0700)
	}
	f, err = os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	defer gz.Close()
	// Extract only the pinned regular binary, never paths or links from the archive.
	tr := tar.NewReader(io.LimitReader(gz, 512<<20))
	for {
		entry, err := tr.Next()
		if err != nil {
			return fmt.Errorf("extract %s: %w", asset.member, err)
		}
		if entry.Name != asset.member {
			continue
		}
		if entry.Typeflag != tar.TypeReg || entry.Size <= 0 || entry.Size > 256<<20 {
			return fmt.Errorf("invalid Node.js archive entry")
		}
		out, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
		if err != nil {
			return err
		}
		_, err = io.CopyN(out, tr, entry.Size)
		closeErr := out.Close()
		if err != nil {
			return err
		}
		return closeErr
	}
}
