//go:build linux || android

package main

import (
	"syscall"

	"golang.org/x/sys/unix"
)

// armParentDeathSignal 让 serve 进程在父进程（宿主 Web）退出/被强杀时自动收到 SIGKILL。
// 这样即使宿主没有走插件 dispose（例如强制结束），内核子进程也不会残留并拖住旧 Web / 容器退出。
func armParentDeathSignal() {
	_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0)
}
