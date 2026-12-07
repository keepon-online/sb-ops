//go:build !linux

package socketsever

import "errors"

// 非 Linux 平台没有 netlink inet_diag：占位实现恒报不支持，调用方（内核热重启
// 的残留连接清理）按非致命处理，退回只靠连接跟踪的旧行为。

// ListenPorts 是一组 TCP 端口（主机字节序）。
type ListenPorts map[uint16]struct{}

// ErrNotPermitted 表示缺少销毁权限。
var ErrNotPermitted = errors.ErrUnsupported

func ListenTCPPorts() (ListenPorts, error) { return nil, errors.ErrUnsupported }

func DestroyEstablished(ListenPorts) (int, error) { return 0, errors.ErrUnsupported }
