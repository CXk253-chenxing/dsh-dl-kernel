package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// Android 版内核默认把下载文件落到这里（Android 设备上最常见的用户可见目录）。
const androidDownloadDir = "/storage/emulated/0/Download"

const (
	dirEnv          = "TTS_DIR"       // 环境变量覆盖默认下载目录
	configEnv       = "TTS_CONFIG"    // 自定义配置文件路径
	legacyDirEnv    = "DSH_DL_DIR"    // 旧环境变量（兼容）
	legacyConfigEnv = "DSH_DL_CONFIG" // 旧环境变量（兼容）
)

// envLookup 依次查找环境变量，返回值和命中的变量名。
func envLookup(names ...string) (string, string) {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v, n
		}
	}
	return "", ""
}

// currentGOOS 单独抽出，便于测试时模拟 Android 默认目录。
var currentGOOS = runtime.GOOS

// platformDefaultDownloadDir 返回平台默认下载目录：Android 用 /storage/emulated/0/Download，
// 其它平台沿用 "."。
func platformDefaultDownloadDir(goos string) string {
	if goos == "android" {
		return androidDownloadDir
	}
	return "."
}

// configPath 返回持久化配置路径：优先 $TTS_CONFIG（兼容旧 $DSH_DL_CONFIG），否则 <stateDir>/config.json。
// Android 无 HOME 时 Go 的 UserHomeDir 返回 /sdcard，即 /sdcard/.dsh/tts-kernel/config.json。
func configPath() string {
	if p, _ := envLookup(configEnv, legacyConfigEnv); p != "" {
		return p
	}
	return filepath.Join(defaultStateDir(), "config.json")
}

type dirConfig struct {
	Dir string `json:"dir"`
}

func loadSavedDir() string {
	raw, err := os.ReadFile(configPath())
	if err != nil {
		return ""
	}
	var cfg dirConfig
	if json.Unmarshal(raw, &cfg) != nil {
		return ""
	}
	return strings.TrimSpace(cfg.Dir)
}

func saveSavedDir(dir string) error {
	p := configPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(dirConfig{Dir: dir}, "", "  ")
	if err != nil {
		return err
	}
	tmp := p + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

func clearSavedDir() error {
	err := os.Remove(configPath())
	if err != nil && os.IsNotExist(err) {
		return nil
	}
	return err
}

// expandTilde 展开开头的 ~/（环境变量/配置文件里的路径不会经过 shell 展开）。
func expandTilde(p string) string {
	p = strings.TrimSpace(p)
	if p == "~" || strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// resolveDownloadDir 按优先级解析默认下载目录：
//  1. 环境变量 TTS_DIR（兼容旧 DSH_DL_DIR）
//  2. 持久化配置（tts-kernel dir <目录> / serve setdir 写入）
//  3. 平台默认：Android → /storage/emulated/0/Download，其它 → "."
//
// 返回值第二项是来源说明（env / config / android-default / default）。
func resolveDownloadDir(goos string) (string, string) {
	if v, name := envLookup(dirEnv, legacyDirEnv); v != "" {
		return expandTilde(v), "env:" + name
	}
	if v := loadSavedDir(); v != "" {
		return expandTilde(v), "config:" + configPath()
	}
	if goos == "android" {
		return androidDownloadDir, "android-default"
	}
	return ".", "default"
}

func defaultDownloadDir() string {
	dir, _ := resolveDownloadDir(currentGOOS)
	return dir
}

func downloadDirSource(goos string) string {
	_, source := resolveDownloadDir(goos)
	return source
}

// prepareDownloadDir 规范化（~ 展开、相对路径转绝对路径）并确保目录存在。
func prepareDownloadDir(raw string) (string, error) {
	p := expandTilde(raw)
	if p == "" {
		return "", fmt.Errorf("下载目录不能为空")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(abs, 0o755); err != nil {
		return "", err
	}
	st, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if !st.IsDir() {
		return "", fmt.Errorf("%s 不是目录", abs)
	}
	return abs, nil
}

func printDirInfo(dir, source string, asJSON bool) {
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		_ = enc.Encode(map[string]string{"dir": dir, "source": source})
		return
	}
	fmt.Println(dir)
}

// cmdDir 实现 `tts-kernel dir [目录]`：查看 / 设置 / 重置默认下载目录。
func cmdDir(args []string) int {
	fs := flag.NewFlagSet("dir", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "以 JSON 输出 {dir,source}")
	setFlag := fs.String("set", "", "设置默认下载目录")
	reset := fs.Bool("reset", false, "清除已保存的设置，恢复平台默认目录")
	// 允许目录写在选项前（Go flag 遇到首个位置参数会停止解析）。
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		args = append(append([]string{}, args[1:]...), args[0])
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *reset && (*setFlag != "" || fs.NArg() > 0) {
		fmt.Fprintln(os.Stderr, "--reset 不能和设置目录同时使用")
		return 2
	}
	if *reset {
		if err := clearSavedDir(); err != nil {
			fmt.Fprintln(os.Stderr, "清除设置失败:", err)
			return 1
		}
		dir, source := resolveDownloadDir(currentGOOS)
		if !*asJSON {
			fmt.Printf("已清除设置，当前默认下载目录: %s\n", dir)
			return 0
		}
		printDirInfo(dir, source, true)
		return 0
	}
	target := *setFlag
	if target == "" && fs.NArg() > 0 {
		target = fs.Arg(0)
	}
	if target == "" {
		dir, source := resolveDownloadDir(currentGOOS)
		printDirInfo(dir, source, *asJSON)
		return 0
	}
	abs, err := prepareDownloadDir(target)
	if err != nil {
		fmt.Fprintln(os.Stderr, "设置下载目录失败:", err)
		return 1
	}
	if err := saveSavedDir(abs); err != nil {
		fmt.Fprintln(os.Stderr, "保存下载目录设置失败:", err)
		return 1
	}
	dir, source := resolveDownloadDir(currentGOOS)
	if env, name := envLookup(dirEnv, legacyDirEnv); env != "" {
		fmt.Fprintf(os.Stderr, "提示：环境变量 %s 已设置，当前生效目录仍为 %s\n", name, env)
	}
	if *asJSON {
		printDirInfo(dir, source, true)
		return 0
	}
	if dir == abs {
		fmt.Printf("默认下载目录已设置为: %s\n", abs)
	} else {
		fmt.Printf("已保存默认下载目录: %s\n当前生效目录: %s\n", abs, dir)
	}
	return 0
}

// dirWithinRoots 检查 abs 是否落在 roots 中任意一个目录内（用 realpath 双重判定，防符号链接逃逸）。
func dirWithinRoots(abs string, roots []string) bool {
	inside := func(p, r string) bool {
		rel, err := filepath.Rel(r, p)
		if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
		return true
	}
	realAbs := abs
	if r, err := filepath.EvalSymlinks(abs); err == nil {
		realAbs = r
	}
	for _, root := range roots {
		r := root
		if realR, err := filepath.EvalSymlinks(root); err == nil {
			r = realR
		}
		if inside(abs, root) && inside(realAbs, r) {
			return true
		}
	}
	return false
}
