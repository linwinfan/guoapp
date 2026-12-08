package core

import (
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestNativeReleaseTagAndAssetAddress(t *testing.T) {
	if tag := nativeReleaseTag("2.0.6+118", ""); tag != "app-v2.0.6-118" {
		t.Fatalf("发布标签错误：%s", tag)
	}
	base := "https://github.com/guo/guoapp"
	address := nativeReleaseAssetAddress(base, "2.0.6+118", "guoapp-2.0.6+118-arm64-v8a.apk")
	if !strings.HasPrefix(address, base+"/releases/download/app-v2.0.6-118/") {
		t.Fatalf("更新包地址错误：%s", address)
	}
	if !nativeReleaseAssetURLAllowed(base, address) {
		t.Fatalf("本项目更新包地址被拒绝：%s", address)
	}
	for _, rejected := range []string{
		"https://evil.example/releases/download/app-v2.0.6-118/app.apk",
		base + "/releases/latest/download/app.apk",
		"http://github.com/guo/guoapp/releases/download/app-v2.0.6-118/app.apk",
	} {
		if nativeReleaseAssetURLAllowed(base, rejected) {
			t.Fatalf("非本项目发布地址未被拒绝：%s", rejected)
		}
	}
}

func TestNativeUpdateMirrorCandidates(t *testing.T) {
	previous := nativeUpdateMirrors
	nativeUpdateMirrors = "https://gh.example.com/, http://plain.example.com/, not-a-url, https://user@evil.example/"
	defer func() { nativeUpdateMirrors = previous }()
	nativeUpdateStateValue.bind(t.TempDir())
	nativeUpdateStateValue.remember("https://fast.example.com")
	address := "https://github.com/guo/guoapp/releases/latest/download/guoapp-update.json"
	candidates := nativeUpdateMirrorCandidates(address)
	if candidates[0].address != address || candidates[0].prefix != "" {
		t.Fatalf("首选应为直连地址，得到 %+v", candidates[0])
	}
	if candidates[1].prefix != "https://fast.example.com" {
		t.Fatalf("上次成功的镜像应排第二，得到 %+v", candidates[1])
	}
	prefixes := []string{}
	for _, candidate := range candidates {
		prefixes = append(prefixes, candidate.prefix)
	}
	joined := strings.Join(prefixes, ",")
	if !strings.Contains(joined, "https://gh.example.com") {
		t.Fatalf("配置的镜像缺失：%s", joined)
	}
	if strings.Contains(joined, "plain.example.com") || strings.Contains(joined, "evil.example") || strings.Contains(joined, "not-a-url") {
		t.Fatalf("无效镜像未被过滤：%s", joined)
	}
	if candidates[1].address != "https://fast.example.com/"+address {
		t.Fatalf("镜像拼接错误：%s", candidates[1].address)
	}
}

func TestNativeReleaseManifestAssetValidation(t *testing.T) {
	manifest := nativeReleaseManifest{
		Format: 1,
		Assets: map[string]nativeReleaseAsset{
			"android-arm64-v8a":   {File: "guoapp-2.0.6+118-arm64-v8a.apk", MD5: "d16dd6147f8631316856daa351b60f94", Size: 123},
			"android-armeabi-v7a": {File: "../escape.apk"},
			"windows-x64-setup":   {File: "guoapp-setup.exe", MD5: "not-md5"},
			"macos-universal-dmg": {File: "guoapp.dmg", Size: -1},
		},
	}
	if _, ok := manifest.asset("android-arm64-v8a"); !ok {
		t.Fatal("有效更新包被拒绝")
	}
	for _, channel := range []string{"android-armeabi-v7a", "windows-x64-setup", "macos-universal-dmg", "unknown-channel", ""} {
		if _, ok := manifest.asset(channel); ok {
			t.Fatalf("无效更新包未被拒绝：%s", channel)
		}
	}
}

func TestNativeUpdateDownloadVerifiesMD5AndKeepsCache(t *testing.T) {
	payload := []byte(strings.Repeat("guoapp-update-payload", 4096))
	digest := fmt.Sprintf("%x", md5.Sum(payload))
	broken := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Write([]byte("broken"))
	}))
	defer broken.Close()
	served := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		writer.Write(payload)
	}))
	defer served.Close()

	engine, err := newNativeEngine(t.TempDir(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	nativeUpdateStateValue.bind(t.TempDir())
	directory := t.TempDir()
	target := filepath.Join(directory, "app.apk")
	asset := nativeReleaseAsset{File: "app.apk", MD5: digest, Size: int64(len(payload))}

	if err := engine.fetchUpdateAsset(context.Background(), broken.URL, asset, target); err == nil {
		t.Fatal("校验失败的更新包应当报错")
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("校验失败后不应留下更新包")
	}
	if _, err = os.Stat(target + ".part"); !os.IsNotExist(err) {
		t.Fatal("校验失败后未清理临时文件")
	}

	if err := engine.fetchUpdateAsset(context.Background(), served.URL, asset, target); err != nil {
		t.Fatalf("下载更新包失败：%v", err)
	}
	raw, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != string(payload) {
		t.Fatal("下载内容与更新包不一致")
	}
	if _, err = os.Stat(target + ".part"); !os.IsNotExist(err) {
		t.Fatal("临时文件未清理")
	}
	if !nativeUpdateCached(target, asset) {
		t.Fatal("已校验的更新包应可复用")
	}
	if nativeUpdateCached(target, nativeReleaseAsset{File: "app.apk", MD5: strings.Repeat("0", 32)}) {
		t.Fatal("校验值不同的更新包不应复用")
	}
	if nativeUpdateCached(target, nativeReleaseAsset{File: "app.apk", MD5: digest, Size: int64(len(payload) + 1)}) {
		t.Fatal("大小不符的更新包不应复用")
	}
}

func TestNativeUpdateChannelMatchesBuildTargets(t *testing.T) {
	for _, channel := range []string{
		"android-arm64-v8a", "android-armeabi-v7a", "android-x86_64",
		"windows-x64-setup", "macos-universal-dmg", "linux-x86_64-appimage",
	} {
		if !nativeUpdateChannelPattern.MatchString(channel) {
			t.Fatalf("更新通道命名不符合约束：%s", channel)
		}
	}
}

func TestNativeUpdatePruneKeepsCurrentPackage(t *testing.T) {
	directory := t.TempDir()
	keep := filepath.Join(directory, "guoapp-2.0.6+118-arm64-v8a.apk")
	for _, name := range []string{
		"guoapp-2.0.5+117-arm64-v8a.apk",
		"guoapp-2.0.6+118-arm64-v8a.apk.part",
		"guoapp-2.0.4+116-armeabi-v7a.apk",
	} {
		if err := os.WriteFile(filepath.Join(directory, name), []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(keep, []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	nativeUpdatePrune(directory, keep)
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != filepath.Base(keep) {
		names := []string{}
		for _, entry := range entries {
			names = append(names, entry.Name())
		}
		t.Fatalf("旧更新包未清理，剩余 %v", names)
	}
}

func TestNativeUpdateStateSingleTaskAndSettle(t *testing.T) {
	nativeUpdateStateValue.bind(t.TempDir())
	asset := nativeReleaseAsset{File: "app.apk", Size: 100}
	if err := nativeUpdateStateValue.begin("android-arm64-v8a"); err != nil {
		t.Fatal(err)
	}
	if err := nativeUpdateStateValue.begin("android-arm64-v8a"); err == nil {
		t.Fatal("同时只应允许一个更新下载")
	}
	if progress := nativeUpdateStateValue.snapshot(); !progress.Active {
		t.Fatal("开始下载后应标记为进行中")
	}
	nativeUpdateStateValue.succeed("android-arm64-v8a", asset, "/tmp/app.apk")
	progress := nativeUpdateStateValue.snapshot()
	if progress.Active || progress.Error != "" || progress.Path != "/tmp/app.apk" || progress.Received != 100 {
		t.Fatalf("下载完成状态错误：%+v", progress)
	}
	if err := nativeUpdateStateValue.begin("android-arm64-v8a"); err != nil {
		t.Fatalf("上一任务结束后应能再次下载：%v", err)
	}
	nativeUpdateStateValue.fail("android-arm64-v8a", "app.apk", errors.New("网络中断"))
	progress = nativeUpdateStateValue.snapshot()
	if progress.Active || progress.Error != "网络中断" || progress.Path != "" {
		t.Fatalf("下载失败状态错误：%+v", progress)
	}
	if err := nativeUpdateStateValue.cancelDownload(); err != nil {
		t.Fatalf("无进行中任务时取消应直接返回：%v", err)
	}
}

func TestNativeUpdateBuiltinMirrorPool(t *testing.T) {
	previous := nativeUpdateMirrors
	defer func() { nativeUpdateMirrors = previous }()
	nativeUpdateStateValue.bind(t.TempDir())
	address := "https://github.com/guo/guoapp/releases/latest/download/guoapp-update.json"

	nativeUpdateMirrors = ""
	candidates := nativeUpdateMirrorCandidates(address)
	if len(candidates) != len(nativeUpdateDefaultMirrors)+1 {
		t.Fatalf("内置池候选数不符：%d，期望 %d", len(candidates), len(nativeUpdateDefaultMirrors)+1)
	}
	if candidates[0].address != address || candidates[0].prefix != "" {
		t.Fatalf("内置池启用时首选仍应为直连：%+v", candidates[0])
	}
	for index, candidate := range candidates[1:] {
		if candidate.prefix == "" || !strings.HasPrefix(candidate.address, candidate.prefix+"/") {
			t.Fatalf("第 %d 个内置镜像拼接错误：%+v", index+1, candidate)
		}
	}

	nativeUpdateMirrors = nativeUpdateMirrorsDisabled
	only := nativeUpdateMirrorCandidates(address)
	if len(only) != 1 || only[0].address != address {
		t.Fatalf("设为 off 后应只保留直连：%+v", only)
	}

	nativeUpdateMirrors = "https://extra.example.com/"
	appended := nativeUpdateMirrorCandidates(address)
	if len(appended) != len(nativeUpdateDefaultMirrors)+2 {
		t.Fatalf("自定义镜像应追加在内置池之后：%d", len(appended))
	}
	if last := appended[len(appended)-1]; last.prefix != "https://extra.example.com" {
		t.Fatalf("自定义镜像未追加到末尾：%+v", last)
	}
}

func TestNativeUpdateDefaultMirrorsAreWellFormed(t *testing.T) {
	seen := map[string]bool{}
	for _, prefix := range nativeUpdateDefaultMirrors {
		if seen[prefix] {
			t.Fatalf("内置镜像重复：%s", prefix)
		}
		seen[prefix] = true
		if !strings.HasPrefix(prefix, "https://") || strings.Contains(prefix, "@") {
			t.Fatalf("内置镜像必须是不带账号的 https 地址：%s", prefix)
		}
		if _, ok := nativeUpdateMirrorCandidate("https://github.com/x/y", prefix); !ok {
			t.Fatalf("内置镜像无法参与拼接：%s", prefix)
		}
	}
	if len(nativeUpdateDefaultMirrors) < 3 {
		t.Fatalf("内置镜像池至少要有 3 个冗余，当前 %d", len(nativeUpdateDefaultMirrors))
	}
}

func TestNativeReleaseBaseURLAcceptsRepositoryPath(t *testing.T) {
	previous := nativeProjectURL
	defer func() { nativeProjectURL = previous }()
	for _, accepted := range []string{
		"https://github.com/linwinfan/guoapp",
		"https://github.com/linwinfan/guoapp/",
		"https://gitlab.example.com/group/sub/project",
	} {
		nativeProjectURL = accepted
		base, err := nativeReleaseBaseURL()
		if err != nil {
			t.Fatalf("仓库地址应被接受 %q：%v", accepted, err)
		}
		if strings.HasSuffix(base, "/") {
			t.Fatalf("尾部斜杠未去除：%s", base)
		}
	}
	manifest := nativeReleaseManifestAddress("https://github.com/linwinfan/guoapp")
	if manifest != "https://github.com/linwinfan/guoapp/releases/latest/download/guoapp-update.json" {
		t.Fatalf("清单地址错误：%s", manifest)
	}
	asset := nativeReleaseAssetAddress("https://github.com/linwinfan/guoapp", "2.99.0+9999", "guoapp-2.99.0+9999-x86_64.apk")
	if !nativeReleaseAssetURLAllowed("https://github.com/linwinfan/guoapp", asset) {
		t.Fatalf("本项目更新包地址被拒绝：%s", asset)
	}
	if nativeReleaseAssetURLAllowed("https://github.com/linwinfan/guoapp", "https://github.com/other/repo/releases/download/app-v1/a.apk") {
		t.Fatal("跨仓库更新包地址未被拒绝")
	}
	for _, rejected := range []string{
		"", "http://github.com/a/b", "https://user@github.com/a/b",
		"https://github.com/a/b?x=1", "https://github.com/a/b#frag", "不是地址",
	} {
		nativeProjectURL = rejected
		if _, err := nativeReleaseBaseURL(); err == nil {
			t.Fatalf("应拒绝项目地址 %q", rejected)
		}
	}
}

func TestNativeUpdateAbandonedDownloadRemovesPart(t *testing.T) {
	body := strings.Repeat("x", 4096)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", fmt.Sprint(len(body)*40))
		writer.Write([]byte(body))
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	engine, err := newNativeEngine(t.TempDir(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	nativeUpdateStateValue.bind(t.TempDir())
	target := filepath.Join(t.TempDir(), "app.apk")
	asset := nativeReleaseAsset{File: "app.apk", MD5: strings.Repeat("a", 32), Size: int64(len(body) * 40)}
	if err := engine.fetchUpdateAsset(context.Background(), server.URL, asset, target); err == nil {
		t.Fatal("传输中断应报错")
	}
	if _, err = os.Stat(target); !os.IsNotExist(err) {
		t.Fatal("中断后不应留下更新包")
	}
	if _, err = os.Stat(target + ".part"); !os.IsNotExist(err) {
		t.Fatal("中断后未清理临时文件")
	}
}

func TestNativeUpdateStalledDownloadIsAborted(t *testing.T) {
	previousIdle, previousTick := nativeUpdateIdleTimeout, nativeUpdateWatchdogTick
	nativeUpdateIdleTimeout = 300 * time.Millisecond
	nativeUpdateWatchdogTick = 80 * time.Millisecond
	defer func() {
		nativeUpdateIdleTimeout = previousIdle
		nativeUpdateWatchdogTick = previousTick
	}()
	release := make(chan struct{})
	defer close(release)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		writer.Header().Set("Content-Length", "10485760")
		writer.Write([]byte("stalled"))
		if flusher, ok := writer.(http.Flusher); ok {
			flusher.Flush()
		}
		select {
		case <-release:
		case <-request.Context().Done():
		}
	}))
	defer server.Close()
	engine, err := newNativeEngine(t.TempDir(), t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	nativeUpdateStateValue.bind(t.TempDir())
	target := filepath.Join(t.TempDir(), "app.apk")
	asset := nativeReleaseAsset{File: "app.apk", MD5: strings.Repeat("b", 32), Size: 10485760}
	started := time.Now()
	if err = engine.fetchUpdateAsset(context.Background(), server.URL, asset, target); err == nil {
		t.Fatal("停滞的传输应被中断并报错")
	}
	if elapsed := time.Since(started); elapsed > 10*time.Second {
		t.Fatalf("停滞传输耗时 %v，看门狗未生效", elapsed)
	}
	if _, err = os.Stat(target + ".part"); !os.IsNotExist(err) {
		t.Fatal("停滞中断后未清理临时文件")
	}
}

func TestNativeAppBuildNumberMatchesDartNormalization(t *testing.T) {
	cases := map[string]int{
		"2.0.6+118":   118,
		"2.0.5+1101":  101,
		"2.0.5+2101":  101,
		"2.0.5+4101":  101,
		"2.99.0+9999": 999,
		"2.99.0+999":  999,
		"1.0.0+0":     0,
		"2.0.6":       0,
	}
	for version, want := range cases {
		got, valid := nativeAppBuildNumber(version)
		if version == "2.0.6" {
			if valid {
				t.Fatalf("缺少构建号的版本号应无效：%s", version)
			}
			continue
		}
		if !valid || got != want {
			t.Fatalf("%s 归一结果 %d/%v，期望 %d", version, got, valid, want)
		}
	}
	// 同一版本的不同架构构建号必须判定为无更新，否则会反复提示更新自己。
	current, _ := nativeAppBuildNumber("2.99.0+999")
	latest, _ := nativeAppBuildNumber("2.99.0+9999")
	if current != 999 || latest != 999 {
		t.Fatalf("同版本不同写法归一不一致：current=%d latest=%d", current, latest)
	}
	if latest > current {
		t.Fatalf("同版本不同前缀被判定为有更新：%d > %d", latest, current)
	}
}
