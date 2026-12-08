package core

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	nativeReleaseManifestName   = "guoapp-update.json"
	nativeReleaseManifestLimit  = 64 << 10
	nativeReleaseProbeTimeout   = 20 * time.Second
	nativeUpdateDownloadWindow  = 40 * time.Minute
	nativeUpdateProgressStep    = 256 << 10
	nativeUpdateMirrorsDisabled = "off"
)

var nativeUpdateMirrors = ""

var (
	nativeUpdateIdleTimeout  = 90 * time.Second
	nativeUpdateWatchdogTick = 15 * time.Second
)

var (
	nativeMD5Pattern             = regexp.MustCompile(`^[0-9a-fA-F]{32}$`)
	nativeUpdateAssetNamePattern = regexp.MustCompile(`^[A-Za-z0-9._+-]{1,120}$`)
	nativeUpdateChannelPattern   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
)

type nativeReleaseAsset struct {
	File string `json:"file"`
	MD5  string `json:"md5,omitempty"`
	Size int64  `json:"size,omitempty"`
}

type nativeReleaseManifest struct {
	Format  int                           `json:"format"`
	Version string                        `json:"version"`
	Channel string                        `json:"channel,omitempty"`
	Notes   string                        `json:"notes,omitempty"`
	Assets  map[string]nativeReleaseAsset `json:"assets"`
}

type nativeUpdateMirror struct {
	address string
	prefix  string
}

type nativeUpdateProgress struct {
	Active    bool   `json:"active"`
	Channel   string `json:"channel,omitempty"`
	File      string `json:"file,omitempty"`
	Path      string `json:"path,omitempty"`
	Received  int64  `json:"received"`
	Total     int64  `json:"total"`
	Mirror    string `json:"mirror,omitempty"`
	Error     string `json:"error,omitempty"`
	StartedAt int64  `json:"startedAt"`
}

type nativeUpdateState struct {
	mu        sync.Mutex
	progress  nativeUpdateProgress
	prefix    string
	directory string
	cancel    context.CancelFunc
	done      chan struct{}
}

var nativeUpdateStateValue = &nativeUpdateState{}

func (state *nativeUpdateState) bind(directory string) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.directory == directory {
		return
	}
	state.directory = directory
	state.prefix = ""
}

func (state *nativeUpdateState) mirrorFile() string {
	if state.directory == "" {
		return ""
	}
	return filepath.Join(state.directory, "update-mirror")
}

func (state *nativeUpdateState) mirrorLocked() string {
	if state.prefix != "" {
		return state.prefix
	}
	file := state.mirrorFile()
	if file == "" {
		return ""
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return ""
	}
	state.prefix = strings.TrimRight(strings.TrimSpace(string(raw)), "/")
	return state.prefix
}

func (state *nativeUpdateState) remember(prefix string) {
	prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.prefix == prefix {
		return
	}
	state.prefix = prefix
	file := state.mirrorFile()
	if file == "" {
		return
	}
	if prefix == "" {
		_ = os.Remove(file)
		return
	}
	if err := os.MkdirAll(state.directory, 0700); err != nil {
		return
	}
	_ = os.WriteFile(file, []byte(prefix), 0600)
}

func (state *nativeUpdateState) snapshot() nativeUpdateProgress {
	state.mu.Lock()
	defer state.mu.Unlock()
	return state.progress
}

func (state *nativeUpdateState) update(mutate func(*nativeUpdateProgress)) {
	state.mu.Lock()
	defer state.mu.Unlock()
	mutate(&state.progress)
}

func (state *nativeUpdateState) begin(channel string) error {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.progress.Active {
		return errors.New("正在下载更新包，请稍候")
	}
	state.progress = nativeUpdateProgress{
		Active: true, Channel: channel, StartedAt: time.Now().UnixMilli(),
	}
	state.done = make(chan struct{})
	return nil
}

func (state *nativeUpdateState) attach(cancel context.CancelFunc) {
	state.mu.Lock()
	state.cancel = cancel
	state.mu.Unlock()
}

func (state *nativeUpdateState) switchMirror(prefix, file string) {
	state.update(func(progress *nativeUpdateProgress) {
		progress.Mirror = prefix
		progress.File = file
		progress.Received = 0
		progress.Error = ""
	})
}

func (state *nativeUpdateState) succeed(channel string, asset nativeReleaseAsset, target string) {
	state.settle(func(progress *nativeUpdateProgress) {
		progress.Channel = channel
		progress.File = asset.File
		progress.Path = target
		progress.Error = ""
		if asset.Size > 0 {
			progress.Total = asset.Size
		}
		progress.Received = progress.Total
	})
}

func (state *nativeUpdateState) fail(channel, file string, cause error) {
	message := "更新包下载失败"
	if cause != nil {
		message = PublicError(cause).Error()
	}
	state.settle(func(progress *nativeUpdateProgress) {
		progress.Channel = channel
		if file != "" {
			progress.File = file
		}
		progress.Path = ""
		progress.Error = message
	})
}

func (state *nativeUpdateState) settle(mutate func(*nativeUpdateProgress)) {
	state.mu.Lock()
	mutate(&state.progress)
	state.progress.Active = false
	done := state.done
	state.done = nil
	state.cancel = nil
	state.mu.Unlock()
	if done != nil {
		close(done)
	}
}

func (state *nativeUpdateState) cancelDownload() error {
	state.mu.Lock()
	if !state.progress.Active {
		state.mu.Unlock()
		return nil
	}
	cancel := state.cancel
	done := state.done
	state.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			return errors.New("更新下载未能取消")
		}
	}
	return nil
}

// 内置 GitHub 加速镜像，按实测响应速度排序；UPDATE_MIRRORS 追加在内置之后。
var nativeUpdateDefaultMirrors = []string{
	"https://gh-proxy.com/",
	"https://gh-proxy.org/",
	"https://v4.gh-proxy.org/",
	"https://ghp.keleyaa.com/",
	"https://fastgit.cc/",
	"https://gh.chjina.com/",
	"https://ghproxy.net/",
}

func nativeUpdateMirrorPrefixes() []string {
	prefixes := []string{}
	seen := map[string]bool{}
	add := func(prefix string) {
		prefix = strings.TrimRight(strings.TrimSpace(prefix), "/")
		if prefix == "" || seen[prefix] {
			return
		}
		if _, ok := nativeUpdateMirrorCandidate("https://example.invalid/x", prefix); !ok {
			return
		}
		seen[prefix] = true
		prefixes = append(prefixes, prefix)
	}
	nativeUpdateStateValue.mu.Lock()
	add(nativeUpdateStateValue.mirrorLocked())
	nativeUpdateStateValue.mu.Unlock()
	if nativeUpdateMirrors != nativeUpdateMirrorsDisabled {
		for _, prefix := range nativeUpdateDefaultMirrors {
			add(prefix)
		}
	}
	for _, prefix := range strings.Split(nativeUpdateMirrors, ",") {
		add(prefix)
	}
	return prefixes
}

func nativeUpdateMirrorCandidate(address, prefix string) (string, bool) {
	if prefix == "" {
		return address, true
	}
	parsed, err := url.Parse(prefix)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil {
		return "", false
	}
	return strings.TrimRight(prefix, "/") + "/" + address, true
}

func nativeUpdateMirrorCandidates(address string) []nativeUpdateMirror {
	candidates := []nativeUpdateMirror{{address: address}}
	for _, prefix := range nativeUpdateMirrorPrefixes() {
		mirrored, ok := nativeUpdateMirrorCandidate(address, prefix)
		if !ok {
			continue
		}
		candidates = append(candidates, nativeUpdateMirror{address: mirrored, prefix: prefix})
	}
	return candidates
}

func nativeUpdateChannel() string {
	switch runtime.GOOS {
	case "android":
		switch runtime.GOARCH {
		case "arm64":
			return "android-arm64-v8a"
		case "arm":
			return "android-armeabi-v7a"
		case "386", "amd64":
			return "android-x86_64"
		}
	case "windows":
		if runtime.GOARCH == "amd64" {
			return "windows-x64-setup"
		}
	case "darwin":
		return "macos-universal-dmg"
	case "linux":
		if runtime.GOARCH == "amd64" {
			return "linux-x86_64-appimage"
		}
	}
	return ""
}

func nativeReleaseBaseURL() (string, error) {
	project := strings.TrimRight(strings.TrimSpace(nativeProjectURL), "/")
	if project == "" {
		return "", errors.New("这个安装包没有配置项目地址，无法从发布页检查更新")
	}
	parsed, err := url.Parse(project)
	if err != nil || parsed.Scheme != "https" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", errors.New("这个安装包的项目地址无效，无法从发布页检查更新")
	}
	return strings.TrimRight(project, "/"), nil
}

func nativeReleaseManifestAddress(base string) string {
	return base + "/releases/latest/download/" + nativeReleaseManifestName
}

func nativeReleaseAssetAddress(base, version, file string) string {
	return base + "/releases/download/" + nativeReleaseTag(version, "") + "/" + url.PathEscape(file)
}

func nativeReleaseAssetURLAllowed(base, address string) bool {
	project, err := url.Parse(base)
	parsed, parseErr := url.Parse(address)
	if parseErr != nil || err != nil {
		return false
	}
	if parsed.Scheme != "https" || parsed.Host != project.Host || parsed.User != nil {
		return false
	}
	return strings.HasPrefix(parsed.Path, strings.TrimRight(project.Path, "/")+"/releases/download/")
}

func (manifest nativeReleaseManifest) asset(channel string) (nativeReleaseAsset, bool) {
	if !nativeUpdateChannelPattern.MatchString(channel) {
		return nativeReleaseAsset{}, false
	}
	asset, ok := manifest.Assets[channel]
	if !ok || !nativeUpdateAssetNamePattern.MatchString(asset.File) || asset.Size < 0 {
		return nativeReleaseAsset{}, false
	}
	if asset.MD5 != "" && !nativeMD5Pattern.MatchString(asset.MD5) {
		return nativeReleaseAsset{}, false
	}
	return asset, true
}

func (engine *nativeEngine) readReleaseManifest(ctx context.Context, address string) (nativeReleaseManifest, error) {
	ctx, cancel := context.WithTimeout(ctx, nativeReleaseProbeTimeout)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return nativeReleaseManifest{}, err
	}
	request.Header.Set("User-Agent", UserAgent)
	request.Header.Set("Accept", "application/json")
	client := *engine.downloader.client
	client.Timeout = nativeReleaseProbeTimeout
	response, err := client.Do(request)
	if err != nil {
		return nativeReleaseManifest{}, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nativeReleaseManifest{}, fmt.Errorf("HTTP %d", response.StatusCode)
	}
	raw, err := readLimitedBody(response.Body, nativeReleaseManifestLimit)
	if err != nil {
		return nativeReleaseManifest{}, errors.New("更新清单过大")
	}
	var manifest nativeReleaseManifest
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return nativeReleaseManifest{}, errors.New("更新清单格式无效")
	}
	if manifest.Format != 1 {
		return nativeReleaseManifest{}, fmt.Errorf("更新清单为第 %d 版，当前应用不支持", manifest.Format)
	}
	return manifest, nil
}

func (engine *nativeEngine) fetchReleaseManifest(ctx context.Context, base string) (nativeReleaseManifest, string, error) {
	address := nativeReleaseManifestAddress(base)
	var lastErr error
	for _, candidate := range nativeUpdateMirrorCandidates(address) {
		manifest, err := engine.readReleaseManifest(ctx, candidate.address)
		if err != nil {
			lastErr = err
			continue
		}
		return manifest, candidate.prefix, nil
	}
	if lastErr == nil {
		lastErr = errors.New("更新清单不可用")
	}
	return nativeReleaseManifest{}, "", lastErr
}

func (engine *nativeEngine) releaseUpdate(ctx context.Context, version string) (nativeReleaseManifest, string, error) {
	base, err := nativeReleaseBaseURL()
	if err != nil {
		return nativeReleaseManifest{}, "", err
	}
	manifest, prefix, err := engine.fetchReleaseManifest(ctx, base)
	if err != nil {
		return nativeReleaseManifest{}, "", err
	}
	nativeUpdateStateValue.remember(prefix)
	return manifest, base, nil
}

func (engine *nativeEngine) checkReleaseUpdate(ctx context.Context, version string) (nativeUpdate, error) {
	current, valid := nativeAppBuildNumber(version)
	if !valid {
		return nativeUpdate{}, errors.New("应用版本号无效")
	}
	manifest, base, err := engine.releaseUpdate(ctx, version)
	if err != nil {
		return nativeUpdate{}, fmt.Errorf("发布页检查更新失败：%w", err)
	}
	number, valid := nativeAppBuildNumber(manifest.Version)
	if !valid {
		return nativeUpdate{}, errors.New("更新清单没有返回有效的版本号")
	}
	if number <= current {
		return nativeUpdate{}, nil
	}
	channel := nativeUpdateChannel()
	_, updatable := manifest.asset(channel)
	releaseURL := base + "/releases/tag/" + nativeReleaseTag(manifest.Version, "")
	return nativeUpdate{
		Available:   true,
		Version:     manifest.Version,
		URL:         releaseURL,
		Channel:     channel,
		Notes:       manifest.Notes,
		Updatable:   updatable,
		DownloadURL: nativeReleaseDownloadURL(
			manifest.Version,
			releaseURL,
			runtime.GOOS,
			runtime.GOARCH,
			isPortableWindows(),
		),
	}, nil
}

func nativeUpdatePrune(directory, keep string) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := filepath.Join(directory, entry.Name())
		if name == keep {
			continue
		}
		_ = os.Remove(name)
	}
}

func nativeUpdateCached(target string, asset nativeReleaseAsset) bool {
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		return false
	}
	if asset.Size > 0 && info.Size() != asset.Size {
		return false
	}
	if asset.MD5 == "" {
		return true
	}
	digest, err := nativeFileMD5(target)
	return err == nil && strings.EqualFold(digest, asset.MD5)
}

func nativeFileMD5(file string) (string, error) {
	handle, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer handle.Close()
	digest := md5.New()
	if _, err = io.Copy(digest, handle); err != nil {
		return "", err
	}
	return hex.EncodeToString(digest.Sum(nil)), nil
}

func (engine *nativeEngine) updateProgress() nativeUpdateProgress {
	return nativeUpdateStateValue.snapshot()
}

func (engine *nativeEngine) startUpdateDownload(input nativeInput) error {
	channel := strings.TrimSpace(input.Channel)
	if channel == "" {
		channel = nativeUpdateChannel()
	}
	directory := strings.TrimSpace(input.Directory)
	if directory == "" || !filepath.IsAbs(directory) {
		return errors.New("未指定更新包保存目录")
	}
	version := strings.TrimSpace(input.Version)
	if _, valid := nativeAppBuildNumber(version); !valid {
		return errors.New("应用版本号无效")
	}
	if channel == "" || !nativeUpdateChannelPattern.MatchString(channel) {
		return errors.New("当前设备没有可用的更新通道")
	}
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	if err := nativeUpdateStateValue.begin(channel); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), nativeUpdateDownloadWindow)
	nativeUpdateStateValue.attach(cancel)
	go func() {
		defer cancel()
		engine.runUpdateDownload(ctx, version, channel, directory)
	}()
	return nil
}

func (engine *nativeEngine) runUpdateDownload(ctx context.Context, version, channel, directory string) {
	manifest, base, err := engine.releaseUpdate(ctx, version)
	if err != nil {
		nativeUpdateStateValue.fail(channel, "", err)
		return
	}
	current, valid := nativeAppBuildNumber(version)
	if !valid {
		nativeUpdateStateValue.fail(channel, "", errors.New("应用版本号无效"))
		return
	}
	latest, valid := nativeAppBuildNumber(manifest.Version)
	if !valid {
		nativeUpdateStateValue.fail(channel, "", errors.New("更新清单没有返回有效的版本号"))
		return
	}
	if latest <= current {
		nativeUpdateStateValue.fail(channel, "", errors.New("已是最新版本"))
		return
	}
	asset, ok := manifest.asset(channel)
	if !ok {
		nativeUpdateStateValue.fail(channel, "", errors.New("这个安装包没有适配当前设备的更新包"))
		return
	}
	nativeUpdateStateValue.update(func(progress *nativeUpdateProgress) {
		progress.File = asset.File
		progress.Total = asset.Size
	})
	target := filepath.Join(directory, asset.File)
	if nativeUpdateCached(target, asset) {
		nativeUpdatePrune(directory, target)
		nativeUpdateStateValue.succeed(channel, asset, target)
		return
	}
	address := nativeReleaseAssetAddress(base, manifest.Version, asset.File)
	if !nativeReleaseAssetURLAllowed(base, address) {
		nativeUpdateStateValue.fail(channel, asset.File, errors.New("更新包下载地址不属于本项目，已忽略"))
		return
	}
	var lastErr error
	for _, candidate := range nativeUpdateMirrorCandidates(address) {
		nativeUpdateStateValue.switchMirror(candidate.prefix, asset.File)
		err := engine.fetchUpdateAsset(ctx, candidate.address, asset, target)
		if err == nil {
			nativeUpdateStateValue.remember(candidate.prefix)
			nativeUpdatePrune(directory, target)
			nativeUpdateStateValue.succeed(channel, asset, target)
			return
		}
		lastErr = err
		if ctx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("更新包下载失败")
	}
	nativeUpdateStateValue.fail(channel, asset.File, lastErr)
}

func (engine *nativeEngine) cancelUpdate() error {
	return nativeUpdateStateValue.cancelDownload()
}

type nativeUpdateActivityTracker struct{ at atomic.Int64 }

func (tracker *nativeUpdateActivityTracker) Mark() { tracker.at.Store(time.Now().UnixNano()) }

func (tracker *nativeUpdateActivityTracker) idle() time.Duration {
	stamp := tracker.at.Load()
	if stamp == 0 {
		return 0
	}
	return time.Since(time.Unix(0, stamp))
}

var nativeUpdateActivity = &nativeUpdateActivityTracker{}

// 传输停滞时主动断开，交给下一个镜像重试；只靠整体超时会让挂起的连接一直占着下载。
func nativeUpdateWatchdog(cancel context.CancelFunc) func() {
	nativeUpdateActivity.Mark()
	stop := make(chan struct{})
	go func() {
		ticker := time.NewTicker(nativeUpdateWatchdogTick)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if nativeUpdateActivity.idle() > nativeUpdateIdleTimeout {
					cancel()
					return
				}
			}
		}
	}()
	return sync.OnceFunc(func() { close(stop) })
}

func (engine *nativeEngine) fetchUpdateAsset(ctx context.Context, address string, asset nativeReleaseAsset, target string) error {
	ctx, cancel := context.WithTimeout(ctx, nativeUpdateDownloadWindow)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", UserAgent)
	client := *engine.downloader.client
	client.Timeout = 0
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", response.StatusCode)
	}
	stopWatchdog := nativeUpdateWatchdog(cancel)
	defer stopWatchdog()
	total := response.ContentLength
	if total <= 0 {
		total = asset.Size
	}
	part := target + ".part"
	handle, err := os.OpenFile(part, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	digest := md5.New()
	writer := io.MultiWriter(handle, digest)
	buffer := make([]byte, 128<<10)
	var received, reported int64
	for {
		read, readErr := response.Body.Read(buffer)
		if read > 0 {
			nativeUpdateActivity.Mark()
			if _, writeErr := writer.Write(buffer[:read]); writeErr != nil {
				handle.Close()
				os.Remove(part)
				return writeErr
			}
			received += int64(read)
			if received-reported >= nativeUpdateProgressStep || (total > 0 && received >= total) {
				reported = received
				nativeUpdateStateValue.update(func(progress *nativeUpdateProgress) {
					progress.Received = received
					if total > 0 {
						progress.Total = total
					}
				})
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			handle.Close()
			os.Remove(part)
			return readErr
		}
	}
	if err = handle.Sync(); err == nil {
		err = handle.Close()
	} else {
		_ = handle.Close()
	}
	if err != nil {
		os.Remove(part)
		return err
	}
	if asset.MD5 != "" {
		actual := hex.EncodeToString(digest.Sum(nil))
		if !strings.EqualFold(actual, asset.MD5) {
			os.Remove(part)
			return errors.New("更新包校验失败，已丢弃")
		}
	}
	if asset.Size > 0 {
		info, statErr := os.Stat(part)
		if statErr != nil {
			os.Remove(part)
			return statErr
		}
		if info.Size() != asset.Size {
			os.Remove(part)
			return fmt.Errorf("更新包大小不符：期望 %d，实际 %d", asset.Size, info.Size())
		}
	}
	if err = os.Rename(part, target); err != nil {
		os.Remove(part)
		return err
	}
	return nil
}
