package main

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPlatformDefaultDownloadDir(t *testing.T) {
	if got := platformDefaultDownloadDir("android"); got != "/storage/emulated/0/Download" {
		t.Fatalf("android default = %q", got)
	}
	if got := platformDefaultDownloadDir("linux"); got != "." {
		t.Fatalf("linux default = %q", got)
	}
	if got := platformDefaultDownloadDir("windows"); got != "." {
		t.Fatalf("windows default = %q", got)
	}
}

func TestResolveDownloadDirPrecedence(t *testing.T) {
	root := t.TempDir()
	cfg := filepath.Join(root, "config.json")
	t.Setenv(configEnv, cfg)
	t.Setenv(dirEnv, "")

	// 1) 无配置：Android 用 /storage/emulated/0/Download，其它平台 "."
	dir, source := resolveDownloadDir("android")
	if dir != androidDownloadDir || source != "android-default" {
		t.Fatalf("android default: %q %q", dir, source)
	}
	dir, source = resolveDownloadDir("linux")
	if dir != "." || source != "default" {
		t.Fatalf("linux default: %q %q", dir, source)
	}

	// 2) 持久化配置覆盖平台默认
	saved := filepath.Join(root, "saved")
	if err := saveSavedDir(saved); err != nil {
		t.Fatal(err)
	}
	dir, source = resolveDownloadDir("android")
	if dir != saved || !strings.HasPrefix(source, "config:") {
		t.Fatalf("saved config: %q %q", dir, source)
	}

	// 3) 环境变量优先级最高
	envDir := filepath.Join(root, "from-env")
	t.Setenv(dirEnv, envDir)
	dir, source = resolveDownloadDir("android")
	if dir != envDir || source != "env:"+dirEnv {
		t.Fatalf("env override: %q %q", dir, source)
	}

	// 4) 清除设置后回到平台默认（仍受环境变量影响）
	t.Setenv(dirEnv, "")
	if err := clearSavedDir(); err != nil {
		t.Fatal(err)
	}
	dir, _ = resolveDownloadDir("android")
	if dir != androidDownloadDir {
		t.Fatalf("after clear: %q", dir)
	}
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		t.Fatalf("config should be removed, stat err=%v", err)
	}
}

func TestPrepareDownloadDir(t *testing.T) {
	root := t.TempDir()
	target := filepath.Join(root, "a", "b")
	abs, err := prepareDownloadDir(target)
	if err != nil {
		t.Fatal(err)
	}
	if abs != target {
		t.Fatalf("abs = %q, want %q", abs, target)
	}
	if st, err := os.Stat(abs); err != nil || !st.IsDir() {
		t.Fatalf("dir not created: %v", err)
	}
	// 相对路径转绝对路径
	wd, _ := os.Getwd()
	rel := filepath.Join("rel-dir-test")
	defer os.RemoveAll(filepath.Join(wd, rel))
	abs2, err := prepareDownloadDir(rel)
	if err != nil {
		t.Fatal(err)
	}
	if !filepath.IsAbs(abs2) || abs2 != filepath.Join(wd, rel) {
		t.Fatalf("relative dir = %q", abs2)
	}
	// 文件不能当目录
	file := filepath.Join(root, "file.txt")
	if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareDownloadDir(file); err == nil {
		t.Fatal("expected error for regular file")
	}
	if _, err := prepareDownloadDir("  "); err == nil {
		t.Fatal("expected error for empty dir")
	}
}

func TestCurrentGOOSDefault(t *testing.T) {
	// 当前测试进程是 linux；defaultDownloadDir 应返回 "."（除非外部设置了 TTS_DIR / 配置）
	if runtime.GOOS != "android" {
		t.Setenv(configEnv, filepath.Join(t.TempDir(), "config.json"))
		t.Setenv(dirEnv, "")
		if got := defaultDownloadDir(); got != "." {
			t.Fatalf("defaultDownloadDir on %s = %q", runtime.GOOS, got)
		}
	}
}

func TestAndroidStateDirFallback(t *testing.T) {
	old := currentGOOS
	currentGOOS = "android"
	defer func() { currentGOOS = old }()

	t.Setenv("HOME", "/")
	if got := defaultStateDir(); got != "/sdcard/.dsh/tts-kernel" {
		t.Fatalf("state dir with HOME=/ = %q", got)
	}
	t.Setenv("HOME", "/data/local/tmp")
	if got := defaultStateDir(); got != "/data/local/tmp/.dsh/tts-kernel" {
		t.Fatalf("state dir with HOME=/data/local/tmp = %q", got)
	}
}
