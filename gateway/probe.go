package main

import (
	"context"
	"errors"
	"net"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

// probePort 判断 addr:port 能否被 bind，语义与 cmd/main 里 port_available() 的
// Python 实现一致：带 SO_REUSEADDR 真实 bind，TIME_WAIT 残留不会误判成占用。
//
// 返回：0 可用（bind 成功）、1 EADDRINUSE（已被占用）、2 其他错误（地址本身不可用）。
// 调用方（main）直接用返回值当进程退出码，cmd/main 再按 0/1/其他 分流。
func probePort(addr string, port int) int {
	if addr == "" || addr == "*" {
		// 与 cmd/main 的归一化一致：空地址/通配地址按 0.0.0.0 探测
		addr = "0.0.0.0"
	}

	lc := net.ListenConfig{
		Control: func(network, address string, c syscall.RawConn) error {
			if runtime.GOOS != "linux" {
				// 非 Linux 平台没有跨平台的标准库 setsockopt 入口，退回 net 包默认行为
				return nil
			}
			ctrlErr := c.Control(func(fd uintptr) {
				setReuseAddr(fd)
			})
			if ctrlErr != nil {
				// 设置选项失败不应让探测失去意义，仍然尝试 bind；只记日志便于排查
				logf("probe-port: set SO_REUSEADDR on %s failed: %v", address, ctrlErr)
			}
			return nil
		},
	}

	ln, err := lc.Listen(context.Background(), "tcp4", net.JoinHostPort(addr, strconv.Itoa(port)))
	if err != nil {
		if isAddrInUse(err) {
			return 1
		}
		// 例如配置里写了一个本机没有的 IP：这不是"被占用"，不能顺延端口掩盖配置问题
		logf("probe-port: %s:%d is not bindable: %v", addr, port, err)
		return 2
	}
	if cerr := ln.Close(); cerr != nil {
		logf("probe-port: close probe listener: %v", cerr)
	}
	return 0
}

// isAddrInUse 识别"端口已被占用"。
//
// 主路径用 errors.Is 对比 syscall.EADDRINUSE，能穿透 net.OpError/os.SyscallError 包装；
// 再留一个文本兜底，覆盖个别平台把监听错误映射成非 Errno 的情况。
func isAddrInUse(err error) bool {
	if errors.Is(err, syscall.EADDRINUSE) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "address already in use") ||
		strings.Contains(msg, "only one usage of each socket address")
}

// setReuseAddr 在 bind 之前打开 SO_REUSEADDR。
//
// 这里用反射调用 syscall.SetsockoptInt 是不得已：该函数的第一个参数在 Linux 上是
// int，在 Windows 上是 syscall.Handle（uintptr），写死任一种都会让另一平台编译失败；
// 而契约只允许本文件、不允许新增带 //go:build 的文件，因此只能在运行时按实际签名适配。
// 真正的网关二进制是 fnOS/Linux 目标，这里只保证代码在开发机（Windows）上也能编译。
func setReuseAddr(fd uintptr) {
	defer func() {
		// 反射调用若与实际签名不符会 panic；探测端口失败只需要返回"不可用"，
		// 绝不能让一次端口探测把整个进程带走。
		_ = recover()
	}()

	fn := reflect.ValueOf(syscall.SetsockoptInt)
	ft := fn.Type()
	if ft.NumIn() != 4 || ft.IsVariadic() {
		return
	}

	values := [4]int{int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1}
	args := make([]reflect.Value, 4)
	for i := 0; i < 4; i++ {
		pt := ft.In(i)
		switch pt.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			args[i] = reflect.ValueOf(values[i]).Convert(pt)
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
			args[i] = reflect.ValueOf(uint64(values[i])).Convert(pt)
		default:
			return
		}
	}
	// 返回值只有 error；设置失败时 bind 仍按默认行为进行，所以忽略即可
	_ = fn.Call(args)
}
