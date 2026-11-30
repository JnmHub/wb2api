package updates

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const (
	maxBinaryBytes   = 256 << 20 // 256 MiB hard safety cap
	maxChecksumBytes = 4 << 10   // 4 KiB for .sha256 file
)

var (
	ErrSelfUpdateDisabled = errors.New("self-update is not enabled in this runtime")
	ErrUnsupportedTarget  = errors.New("self-update is not supported on this platform")
	ErrApplyInProgress    = errors.New("an update is already in progress")
	ErrAlreadyUpToDate    = errors.New("already running the latest version")
	ErrInvalidVersion     = errors.New("invalid target version tag")
)

type activeUpdateMeta struct {
	Version   string `json:"version"`
	Tag       string `json:"tag"`
	Path      string `json:"path"`
	SHA256    string `json:"sha256"`
	UpdatedAt string `json:"updated_at"`
}

// DetectDeployMode reports "docker" when running inside a container and
// "binary" for standalone host deployments.
func DetectDeployMode() string {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("WB_DEPLOY_MODE"))) {
	case "docker", "container":
		return "docker"
	case "binary", "host":
		return "binary"
	}
	if runtime.GOOS == "linux" {
		if _, err := os.Stat("/.dockerenv"); err == nil {
			return "docker"
		}
		if _, err := os.Stat("/run/.containerenv"); err == nil {
			return "docker"
		}
		if raw, err := os.ReadFile("/proc/1/cgroup"); err == nil {
			lower := strings.ToLower(string(raw))
			if strings.Contains(lower, "docker") || strings.Contains(lower, "containerd") ||
				strings.Contains(lower, "kubepods") || strings.Contains(lower, "lxc") {
				return "docker"
			}
		}
	}
	return "binary"
}

// AssetNameFor maps GOOS/GOARCH to the GitHub Release binary filename.
func AssetNameFor(goos, goarch string) string {
	switch goos + "/" + goarch {
	case "linux/amd64":
		return "wb2api-linux-amd64"
	case "linux/arm64":
		return "wb2api-linux-arm64"
	case "windows/amd64":
		return "wb2api-windows-amd64.exe"
	case "windows/arm64":
		return "wb2api-windows-arm64.exe"
	case "darwin/amd64":
		return "wb2api-darwin-amd64"
	case "darwin/arm64":
		return "wb2api-darwin-arm64"
	default:
		return ""
	}
}

// StartApply kicks off a verified, asynchronous self-update to targetVersion
// (empty = latest stable release). It returns immediately with the live status
// so the caller can poll progress without holding an HTTP request open across
// the download and restart.
func (c *Checker) StartApply(ctx context.Context, targetVersion string, force bool) (Status, error) {
	if c.OnUpgrade == nil {
		return c.Status(), ErrSelfUpdateDisabled
	}
	goos, goarch := c.targetPlatform()
	assetName := AssetNameFor(goos, goarch)
	if assetName == "" {
		return c.Status(), ErrUnsupportedTarget
	}

	c.mu.Lock()
	if c.applying {
		c.mu.Unlock()
		return c.Status(), ErrApplyInProgress
	}
	c.mu.Unlock()

	tag, assets, err := c.resolveTargetRelease(ctx, targetVersion)
	if err != nil {
		return c.Status(), err
	}
	ver := strings.TrimPrefix(tag, "v")
	cur := c.current()
	_, curHasSemver := parseVersion(cur)
	if !force && curHasSemver && !isNewer(ver, cur) {
		return c.Status(), ErrAlreadyUpToDate
	}

	binURL, shaURL := c.resolveAssetURLs(tag, assetName, assets)

	c.mu.Lock()
	if c.applying {
		c.mu.Unlock()
		return c.Status(), ErrApplyInProgress
	}
	c.applying = true
	c.applyStage = "downloading"
	c.applyProgress = 1
	c.applyTarget = tag
	c.applyDetail = fmt.Sprintf("正在下载 %s …", assetName)
	c.applyError = ""
	c.mu.Unlock()

	go c.runApply(tag, ver, assetName, binURL, shaURL, goos)
	return c.Status(), nil
}

func (c *Checker) resolveTargetRelease(ctx context.Context, targetVersion string) (string, []releaseAsset, error) {
	targetVersion = strings.TrimSpace(targetVersion)
	if targetVersion != "" {
		if !tagRE.MatchString(targetVersion) {
			return "", nil, ErrInvalidVersion
		}
		tag := targetVersion
		if !strings.HasPrefix(tag, "v") {
			tag = "v" + tag
		}
		c.mu.Lock()
		cached := c.lastAssets[tag]
		c.mu.Unlock()
		if len(cached) > 0 {
			return tag, cached, nil
		}
		if rel, err := c.fetchReleaseByTag(ctx, tag); err == nil {
			return rel.Tag, rel.Assets, nil
		}
		return tag, nil, nil
	}

	// Default to the latest release (refreshing if not cached yet).
	c.mu.Lock()
	var cachedTag string
	var cachedAssets []releaseAsset
	if c.last != nil && c.last.LatestTag != "" {
		cachedTag = c.last.LatestTag
		cachedAssets = c.lastAssets[cachedTag]
	}
	c.mu.Unlock()
	if cachedTag != "" && len(cachedAssets) > 0 {
		return cachedTag, cachedAssets, nil
	}
	rel, err := c.fetch(ctx)
	if err != nil {
		if cachedTag != "" {
			return cachedTag, cachedAssets, nil
		}
		return "", nil, fmt.Errorf("fetch latest release: %w", err)
	}
	return rel.Tag, rel.Assets, nil
}

func (c *Checker) fetchReleaseByTag(ctx context.Context, tag string) (release, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase()+"/repos/"+c.repo()+"/releases/tags/"+tag, nil)
	if err != nil {
		return release{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", userAgent)
	if tok := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.do(req)
	if err != nil {
		return release{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return release{}, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	var r struct {
		TagName   string `json:"tag_name"`
		HTMLURL   string `json:"html_url"`
		Published string `json:"published_at"`
		Assets    []struct {
			Name               string `json:"name"`
			BrowserDownloadURL string `json:"browser_download_url"`
			Size               int64  `json:"size"`
		} `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxBody)).Decode(&r); err != nil {
		return release{}, fmt.Errorf("invalid JSON")
	}
	if !tagRE.MatchString(r.TagName) {
		return release{}, fmt.Errorf("unexpected release tag")
	}
	rel := release{Tag: r.TagName, URL: r.HTMLURL, Published: r.Published}
	for _, a := range r.Assets {
		if a.Name != "" && a.BrowserDownloadURL != "" {
			rel.Assets = append(rel.Assets, releaseAsset{
				Name: a.Name, DownloadURL: a.BrowserDownloadURL, Size: a.Size,
			})
		}
	}
	return rel, nil
}

func (c *Checker) resolveAssetURLs(tag, assetName string, assets []releaseAsset) (binURL, shaURL string) {
	shaName := assetName + ".sha256"
	for _, a := range assets {
		switch a.Name {
		case assetName:
			binURL = a.DownloadURL
		case shaName:
			shaURL = a.DownloadURL
		}
	}
	base := c.webBase() + "/" + c.repo() + "/releases/download/" + tag
	if binURL == "" {
		binURL = base + "/" + assetName
	}
	if shaURL == "" {
		shaURL = base + "/" + shaName
	}
	if mirror := strings.TrimSpace(os.Getenv("WB_UPDATE_MIRROR")); mirror != "" {
		mirror = strings.TrimRight(mirror, "/") + "/"
		if strings.HasPrefix(binURL, "https://github.com/") {
			binURL = mirror + binURL
		}
		if strings.HasPrefix(shaURL, "https://github.com/") {
			shaURL = mirror + shaURL
		}
	}
	return binURL, shaURL
}

func (c *Checker) setApplyState(stage string, progress int, detail, errMsg string, active bool) {
	c.mu.Lock()
	c.applyStage = stage
	c.applyProgress = progress
	c.applyDetail = detail
	c.applyError = errMsg
	c.applying = active
	c.mu.Unlock()
}

func (c *Checker) downloadClient() *http.Client {
	if c.DownloadClient != nil {
		return c.DownloadClient
	}
	if c.Client != nil {
		return c.Client
	}
	return &http.Client{Timeout: 10 * time.Minute}
}

func (c *Checker) runApply(tag, ver, assetName, binURL, shaURL, goos string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	fail := func(msg string) {
		c.logger().Error("self-update failed", "target", tag, "err", msg)
		c.setApplyState("error", 0, "", msg, false)
	}

	// 1. Download expected SHA-256 checksum first.
	expectedHex, err := c.fetchChecksum(ctx, shaURL)
	if err != nil {
		fail(fmt.Sprintf("下载校验文件 %s.sha256 失败: %v", assetName, err))
		return
	}

	// 2. Download binary to a staging file while hashing on the fly.
	stageDir := c.stagingDir()
	if err := os.MkdirAll(stageDir, 0o755); err != nil {
		fail("创建更新暂存目录失败: " + err.Error())
		return
	}
	tmpFile, err := os.CreateTemp(stageDir, ".wb2api-dl-*")
	if err != nil {
		fail("创建暂存文件失败: " + err.Error())
		return
	}
	tmpPath := tmpFile.Name()
	cleanupTmp := true
	defer func() {
		if cleanupTmp {
			_ = os.Remove(tmpPath)
		}
	}()

	gotHex, size, err := c.downloadBinary(ctx, binURL, tmpFile)
	closeErr := tmpFile.Close()
	if err != nil {
		fail(fmt.Sprintf("下载 %s 失败: %v", assetName, err))
		return
	}
	if closeErr != nil {
		fail("写入暂存文件失败: " + closeErr.Error())
		return
	}

	// 3. Verify SHA-256 and executable magic header.
	c.setApplyState("verifying", 91, fmt.Sprintf("正在校验 SHA-256（%.2f MiB）…", float64(size)/(1024*1024)), "", true)
	if !strings.EqualFold(gotHex, expectedHex) {
		fail(fmt.Sprintf("SHA-256 校验不匹配（期望 %s，实际 %s）", expectedHex[:12], gotHex[:12]))
		return
	}
	if err := verifyBinaryMagic(tmpPath, goos); err != nil {
		fail("二进制格式校验失败: " + err.Error())
		return
	}
	if goos != "windows" {
		if err := os.Chmod(tmpPath, 0o755); err != nil {
			fail("设置可执行权限失败: " + err.Error())
			return
		}
	}

	// 4. Install onto current executable path if writable, else persist under
	// DataDir/.updates (e.g. non-root / read-only rootfs Docker containers).
	c.setApplyState("installing", 95, "正在安装新版本二进制…", "", true)
	targetBin, modeNote, err := c.installBinary(tmpPath, tag, ver, gotHex, goos)
	if err != nil {
		fail("安装新版本失败: " + err.Error())
		return
	}
	cleanupTmp = false

	// 5. Smooth handoff: brief pause so any polling client observes the
	// transition before the server drains in-flight requests and execs.
	c.setApplyState("draining", 98, modeNote+"，正在等待在途请求完成…", "", true)
	time.Sleep(350 * time.Millisecond)
	c.setApplyState("restarting", 100, "正在无缝切换至 "+tag+" …", "", true)

	c.logger().Info("triggering zero-downtime self-update", "target", tag, "bin", targetBin, "note", modeNote)
	if err := c.OnUpgrade(targetBin); err != nil {
		fail("触发无缝重启失败: " + err.Error())
		return
	}
}

func (c *Checker) fetchChecksum(ctx context.Context, shaURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, shaURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.downloadClient().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxChecksumBytes))
	if err != nil {
		return "", err
	}
	return parseSHA256Text(string(raw))
}

func parseSHA256Text(text string) (string, error) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) == 0 {
		return "", errors.New("empty checksum file")
	}
	h := strings.ToLower(fields[0])
	if len(h) != 64 {
		return "", fmt.Errorf("unexpected checksum length %d", len(h))
	}
	if _, err := hex.DecodeString(h); err != nil {
		return "", errors.New("checksum is not valid hex")
	}
	return h, nil
}

func (c *Checker) downloadBinary(ctx context.Context, binURL string, dst *os.File) (string, int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, binURL, nil)
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.downloadClient().Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", 0, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	total := resp.ContentLength
	if total > maxBinaryBytes {
		return "", 0, fmt.Errorf("binary too large (%d bytes)", total)
	}
	hasher := sha256.New()
	reader := io.LimitReader(resp.Body, maxBinaryBytes+1)
	buf := make([]byte, 64*1024)
	var written int64
	lastTick := time.Now()
	for {
		n, rerr := reader.Read(buf)
		if n > 0 {
			if written+int64(n) > maxBinaryBytes {
				return "", written, fmt.Errorf("binary exceeds %d MiB limit", maxBinaryBytes>>20)
			}
			if _, werr := dst.Write(buf[:n]); werr != nil {
				return "", written, werr
			}
			_, _ = hasher.Write(buf[:n])
			written += int64(n)
			if time.Since(lastTick) >= 150*time.Millisecond {
				lastTick = time.Now()
				pct := 10
				detail := fmt.Sprintf("已下载 %.2f MiB", float64(written)/(1024*1024))
				if total > 0 {
					pct = 5 + int((written*85)/total)
					if pct > 89 {
						pct = 89
					}
					detail = fmt.Sprintf("已下载 %.2f / %.2f MiB", float64(written)/(1024*1024), float64(total)/(1024*1024))
				}
				c.setApplyState("downloading", pct, detail, "", true)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", written, rerr
		}
	}
	if written == 0 {
		return "", 0, errors.New("downloaded binary is empty")
	}
	if err := dst.Sync(); err != nil {
		return "", written, err
	}
	return hex.EncodeToString(hasher.Sum(nil)), written, nil
}

func verifyBinaryMagic(path, goos string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var hdr [4]byte
	if _, err := io.ReadFull(f, hdr[:]); err != nil {
		return errors.New("file too short to be an executable")
	}
	switch goos {
	case "linux":
		if !bytes.Equal(hdr[:], []byte{0x7f, 'E', 'L', 'F'}) {
			return errors.New("not a valid Linux ELF binary")
		}
	case "windows":
		if hdr[0] != 'M' || hdr[1] != 'Z' {
			return errors.New("not a valid Windows PE executable")
		}
	case "darwin":
		valid := bytes.Equal(hdr[:], []byte{0xcf, 0xfa, 0xed, 0xfe}) ||
			bytes.Equal(hdr[:], []byte{0xfe, 0xed, 0xfa, 0xcf}) ||
			bytes.Equal(hdr[:], []byte{0xca, 0xfe, 0xba, 0xbe})
		if !valid {
			return errors.New("not a valid macOS Mach-O executable")
		}
	}
	return nil
}

func (c *Checker) stagingDir() string {
	if d := strings.TrimSpace(c.DataDir); d != "" {
		return filepath.Join(d, ".updates")
	}
	return os.TempDir()
}

func (c *Checker) executablePath() (string, error) {
	fn := c.ExecPath
	if fn == nil {
		fn = os.Executable
	}
	p, err := fn()
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil && resolved != "" {
		return resolved, nil
	}
	return p, nil
}

func (c *Checker) installBinary(stagedPath, tag, ver, shaHex, goos string) (targetBin, note string, err error) {
	exePath, exeErr := c.executablePath()
	if exeErr == nil && exePath != "" {
		if err := replaceExecutable(stagedPath, exePath, goos); err == nil {
			// Clear any old fallback pointer so restarts run the replaced binary directly.
			if d := strings.TrimSpace(c.DataDir); d != "" {
				_ = os.Remove(filepath.Join(d, ".updates", "active.json"))
			}
			_ = os.Remove(stagedPath)
			return exePath, "已原地替换可执行文件", nil
		}
	}

	// Fallback for non-root / read-only rootfs Docker containers: install into
	// the persistent writable data volume (<DataDir>/.updates) and record
	// active.json so subsequent container restarts bootstrap the new binary.
	dataDir := strings.TrimSpace(c.DataDir)
	if dataDir == "" {
		return "", "", fmt.Errorf("cannot write executable directory and no writable data directory is configured")
	}
	updatesDir := filepath.Join(dataDir, ".updates")
	if err := os.MkdirAll(updatesDir, 0o755); err != nil {
		return "", "", err
	}
	ext := ""
	if goos == "windows" {
		ext = ".exe"
	}
	destPath := filepath.Join(updatesDir, "wb2api-"+tag+ext)
	if err := moveOrCopy(stagedPath, destPath, goos != "windows"); err != nil {
		return "", "", err
	}
	meta := activeUpdateMeta{
		Version:   ver,
		Tag:       tag,
		Path:      destPath,
		SHA256:    shaHex,
		UpdatedAt: c.now().UTC().Format(time.RFC3339),
	}
	if err := writeActiveMeta(updatesDir, meta); err != nil {
		return "", "", err
	}
	pruneOldCachedBinaries(updatesDir, destPath)
	return destPath, "已写入持久目录（容器热更新模式）", nil
}

func replaceExecutable(stagedPath, exePath, goos string) error {
	dir := filepath.Dir(exePath)
	// Create temp file in the exact target directory so the final Rename is an
	// atomic same-filesystem operation.
	tmp, err := os.CreateTemp(dir, ".wb2api-new-*")
	if err != nil {
		return err
	}
	newPath := tmp.Name()
	if err := copyFileContents(stagedPath, tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(newPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if goos != "windows" {
		if err := os.Chmod(newPath, 0o755); err != nil {
			_ = os.Remove(newPath)
			return err
		}
		if err := os.Rename(newPath, exePath); err != nil {
			_ = os.Remove(newPath)
			return err
		}
		return nil
	}
	// Windows locks a running .exe against direct overwrite, but allows
	// renaming it out of the way before placing the new executable.
	backupPath := exePath + ".old"
	_ = os.Remove(backupPath)
	if err := os.Rename(exePath, backupPath); err != nil {
		_ = os.Remove(newPath)
		return err
	}
	if err := os.Rename(newPath, exePath); err != nil {
		_ = os.Rename(backupPath, exePath)
		_ = os.Remove(newPath)
		return err
	}
	return nil
}

func moveOrCopy(src, dst string, executable bool) error {
	if err := os.Rename(src, dst); err == nil {
		if executable {
			_ = os.Chmod(dst, 0o755)
		}
		return nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".wb2api-copy-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if err := copyFileContents(src, tmp); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if executable {
		if err := os.Chmod(tmpName, 0o755); err != nil {
			_ = os.Remove(tmpName)
			return err
		}
	}
	if err := os.Rename(tmpName, dst); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	_ = os.Remove(src)
	return nil
}

func copyFileContents(srcPath string, dst *os.File) error {
	src, err := os.Open(srcPath)
	if err != nil {
		return err
	}
	defer src.Close()
	if _, err := io.Copy(dst, src); err != nil {
		return err
	}
	return dst.Sync()
}

func writeActiveMeta(updatesDir string, meta activeUpdateMeta) error {
	raw, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(updatesDir, ".active-*.json")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	if _, err := tmp.Write(raw); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	return os.Rename(tmpPath, filepath.Join(updatesDir, "active.json"))
}

func pruneOldCachedBinaries(updatesDir, keepPath string) {
	entries, err := os.ReadDir(updatesDir)
	if err != nil {
		return
	}
	type item struct {
		path string
		mod  time.Time
	}
	var bins []item
	for _, e := range entries {
		if e.IsDir() || !strings.HasPrefix(e.Name(), "wb2api-v") {
			continue
		}
		p := filepath.Join(updatesDir, e.Name())
		if p == keepPath {
			continue
		}
		if info, err := e.Info(); err == nil {
			bins = append(bins, item{path: p, mod: info.ModTime()})
		}
	}
	sort.Slice(bins, func(i, j int) bool { return bins[i].mod.After(bins[j].mod) })
	// Keep 1 previous rollback binary alongside keepPath.
	for i := 1; i < len(bins); i++ {
		_ = os.Remove(bins[i].path)
	}
}

// BootstrapBinary checks whether a verified newer binary was installed into
// <dataDir>/.updates (used when Docker containers restart after an in-container
// hot-update). If the container image itself has been upgraded to an equal or
// newer version, the stale pointer is removed and ok=false is returned.
func BootstrapBinary(dataDir, currentVersion string) (string, bool) {
	dataDir = strings.TrimSpace(dataDir)
	if dataDir == "" {
		return "", false
	}
	updatesDir := filepath.Join(dataDir, ".updates")
	metaPath := filepath.Join(updatesDir, "active.json")
	raw, err := os.ReadFile(metaPath)
	if err != nil {
		return "", false
	}
	var meta activeUpdateMeta
	if err := json.Unmarshal(raw, &meta); err != nil || meta.Path == "" || meta.SHA256 == "" {
		return "", false
	}
	// Safety: ensure target stays strictly inside <dataDir>/.updates.
	cleanDir := filepath.Clean(updatesDir) + string(os.PathSeparator)
	cleanTarget := filepath.Clean(meta.Path)
	if !strings.HasPrefix(cleanTarget, cleanDir) {
		return "", false
	}
	targetInfo, err := os.Stat(cleanTarget)
	if err != nil || !targetInfo.Mode().IsRegular() {
		return "", false
	}

	cur := strings.TrimPrefix(strings.TrimSpace(currentVersion), "v")
	if _, ok := parseVersion(cur); ok {
		if !isNewer(meta.Version, cur) {
			// The container image or host binary is already >= cached update.
			_ = os.Remove(metaPath)
			return "", false
		}
	} else {
		// Non-semver image (e.g. VERSION=dev): only bootstrap if the cached
		// binary is newer than the current executable file on disk.
		if self, err := os.Executable(); err == nil {
			if selfInfo, err := os.Stat(self); err == nil && !targetInfo.ModTime().After(selfInfo.ModTime()) {
				return "", false
			}
		}
	}

	// Verify integrity before ever executing the cached binary.
	gotHex, err := fileSHA256(cleanTarget)
	if err != nil || !strings.EqualFold(gotHex, meta.SHA256) {
		return "", false
	}
	return cleanTarget, true
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// CleanupOldExecutable removes the leftover ".old" backup created during a
// Windows self-update once the new binary has booted.
func CleanupOldExecutable() {
	if exe, err := os.Executable(); err == nil && exe != "" {
		_ = os.Remove(exe + ".old")
	}
}
