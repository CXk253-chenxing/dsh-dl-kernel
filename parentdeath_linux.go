//go:build linux || android

package main

import (
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

// armParentDeathSignal 让 serve 进程在父进程（宿主 Web）退出/被强杀时自动收到 SIGKILL。
// 注意：
//  1. PR_SET_PDEATHSIG 绑定的是“调用线程”退出。Go 多线程调度下，调用它的 OS 线程可能被复用/退出，
//     这里在 cmdServe 的第一行（Go 主 goroutine 刚启动）调用，并配合 ppid 检查降低误判；
//  2. fork 之后、prctl 之前的微窗口：若父进程已死，getppid() 会变成 1（被 init 收养）或不同于调用前记录的 ppid，
//     此时直接退出，不进入下载循环，避免成为孤儿残留进程。
func armParentDeathSignal() {
	before := syscall.Getppid()
	_ = unix.Prctl(unix.PR_SET_PDEATHSIG, uintptr(syscall.SIGKILL), 0, 0, 0)
	after := syscall.Getppid()
	// 仅在 prctl 前后父进程发生变化、且变为 init（ppid=1）时判定为“fork 后父进程已死”。
	// 若一开始父进程就是 pid 1（例如直接由 init 托管启动），before==1 && after==1，不应误杀。
	if before != after && after == 1 {
		os.Exit(0)
	}
}
