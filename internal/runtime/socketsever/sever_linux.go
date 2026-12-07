//go:build linux

// Package socketsever 在内核热重启时销毁旧实例遗留的已建立 TCP 连接。
//
// sing-box 的连接跟踪只登记被路由的流，会话级连接不经登记，Box.Close 关不
// 到它们：gRPC 传输（v2raygrpclite）经 x/net h2c 的 prior-knowledge 路径
// Hijack 连接，已劫持连接不受 http.Server.Close 管；sing-mux 会话在
// common/mux/router.go 被直接交给 mux 服务。旧实例关闭后这些会话原样存活，
// 客户端在其上开的新流全撞已关闭的旧路由器（dns router closed），开多路
// 复用的客户端不自愈（2026-12 生产：两条重启前建立的 gRPC 会话分别存活
// 24h 与 48h+）。本包用 netlink inet_diag 按端口定位并销毁（SOCK_DESTROY，
// 需要 CAP_NET_ADMIN——面板按 root 部署）。
//
// 本仓库锁定的 golang.org/x/sys 只导出 netlink 常量，没有 inet_diag 结构，
// 报文按 include/uapi/linux/inet_diag.h 的布局用 encoding/binary 显式编解码。
package socketsever

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// 报文布局常量（include/uapi/linux/netlink.h 与 inet_diag.h）。
const (
	nlmsgHeaderLen = 16 // sizeof(struct nlmsghdr)
	nlmsgAlignTo   = 4  // NLMSG_ALIGNTO
	diagMsgLen     = 72 // sizeof(struct inet_diag_msg)
	diagSockIDLen  = 48 // sizeof(struct inet_diag_sockid)
	diagReqLen     = 56 // sizeof(struct inet_diag_req_v2)
	socketFdDir    = "/proc/self/fd"
	recvTimeout    = 2 * time.Second
	recvBuffer     = 1 << 16

	// TCP 状态（include/uapi/linux/inet_diag.h 的 inet_diag_state）；锁定的
	// x/sys 版本未导出这两个常量。
	tcpEstablished = 0x1
	tcpListen      = 0xa
)

// ErrNotPermitted 表示缺少 CAP_NET_ADMIN：面板未以 root 运行（开发机、CI）。
var ErrNotPermitted = errors.New("销毁残留连接需要 CAP_NET_ADMIN")

// ListenPorts 是一组 TCP 端口（主机字节序）。
type ListenPorts map[uint16]struct{}

// diagMsg 是 inet_diag_msg 的本包视图。ID 保留 struct inet_diag_sockid 的
// 原始 48 字节（端口为网络字节序），销毁时原样带回给内核。
type diagMsg struct {
	Family uint8
	State  uint8
	ID     [diagSockIDLen]byte
	Inode  uint32
}

// localPort 返回套接字的本地端口（ID[0:2] 即 idiag_sport）。
func (m diagMsg) localPort() uint16 { return binary.BigEndian.Uint16(m.ID[0:2]) }

// ListenTCPPorts 返回本进程当前处于 LISTEN 状态的 TCP 端口。归属按套接字
// inode 判定，同机其它进程的监听不会被算进来。
func ListenTCPPorts() (ListenPorts, error) {
	conn, err := open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	msgs, err := dumpTCP(conn, uint32(1)<<tcpListen)
	if err != nil {
		return nil, err
	}
	own, err := ownSocketInodes()
	if err != nil {
		return nil, err
	}
	return selectListenPorts(msgs, own), nil
}

// DestroyEstablished 销毁本进程持有的、本地端口落在 ports 内的已建立 TCP
// 连接（IPv4 与 IPv6 含 v4 映射），返回销毁条数。归属按套接字 inode 判定：
// 其它进程在同一端口号上的连接不受影响。需要 CAP_NET_ADMIN，缺少时返回
// ErrNotPermitted；连接在列举与销毁之间自行结束的按跳过处理。
func DestroyEstablished(ports ListenPorts) (int, error) {
	if len(ports) == 0 {
		return 0, nil
	}
	conn, err := open()
	if err != nil {
		return 0, err
	}
	defer func() { _ = conn.Close() }()
	msgs, err := dumpTCP(conn, uint32(1)<<tcpEstablished)
	if err != nil {
		return 0, err
	}
	own, err := ownSocketInodes()
	if err != nil {
		return 0, err
	}
	destroyed := 0
	for _, target := range selectTargets(msgs, ports, own) {
		err := conn.destroy(target)
		switch {
		case err == nil:
			destroyed++
		case errors.Is(err, unix.ENOENT), errors.Is(err, unix.ESRCH):
			// 连接已自行结束。
		case errors.Is(err, unix.EPERM):
			return destroyed, ErrNotPermitted
		default:
			return destroyed, fmt.Errorf("销毁残留连接（本地端口 %d）: %w", target.localPort(), err)
		}
	}
	return destroyed, nil
}

// dumpTCP 列举 IPv4 与 IPv6 两族的 TCP 套接字。IPv6 被整体禁用的主机上
// AF_INET6 查询会报不支持，按空集处理。
func dumpTCP(conn *diagConn, states uint32) ([]diagMsg, error) {
	var msgs []diagMsg
	for _, family := range []uint8{unix.AF_INET, unix.AF_INET6} {
		batch, err := conn.dump(family, states)
		if errors.Is(err, unix.EAFNOSUPPORT) || errors.Is(err, unix.EPROTONOSUPPORT) {
			continue
		}
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, batch...)
	}
	return msgs, nil
}

// selectListenPorts 挑出本进程持有的监听套接字对应的端口。
func selectListenPorts(msgs []diagMsg, own map[uint32]struct{}) ListenPorts {
	ports := ListenPorts{}
	for _, msg := range msgs {
		if msg.State != tcpListen {
			continue
		}
		if _, mine := own[msg.Inode]; mine {
			ports[msg.localPort()] = struct{}{}
		}
	}
	return ports
}

// selectTargets 挑出本进程持有、处于 ESTABLISHED 且本地端口命中的套接字。
func selectTargets(msgs []diagMsg, ports ListenPorts, own map[uint32]struct{}) []diagMsg {
	targets := make([]diagMsg, 0, len(msgs))
	for _, msg := range msgs {
		if msg.State != tcpEstablished {
			continue
		}
		if _, wanted := ports[msg.localPort()]; !wanted {
			continue
		}
		if _, mine := own[msg.Inode]; !mine {
			continue
		}
		targets = append(targets, msg)
	}
	return targets
}

// ownSocketInodes 读取本进程全部套接字的 inode（/proc/self/fd 里的 "socket:[N]"）。
func ownSocketInodes() (map[uint32]struct{}, error) {
	entries, err := os.ReadDir(socketFdDir)
	if err != nil {
		return nil, fmt.Errorf("列出本进程文件描述符: %w", err)
	}
	own := make(map[uint32]struct{}, len(entries))
	for _, entry := range entries {
		target, err := os.Readlink(filepath.Join(socketFdDir, entry.Name()))
		if err != nil {
			continue // fd 在遍历间已关闭
		}
		if inode, ok := socketInode(target); ok {
			own[inode] = struct{}{}
		}
	}
	return own, nil
}

// socketInode 解析 readlink 结果 "socket:[123]"。
func socketInode(target string) (uint32, bool) {
	if !strings.HasPrefix(target, "socket:[") || !strings.HasSuffix(target, "]") {
		return 0, false
	}
	digits := strings.TrimSuffix(strings.TrimPrefix(target, "socket:["), "]")
	if digits == "" {
		return 0, false
	}
	for i := 0; i < len(digits); i++ {
		if digits[i] < '0' || digits[i] > '9' {
			return 0, false
		}
	}
	inode, err := strconv.ParseUint(digits, 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(inode), true
}

type diagConn struct {
	fd  int
	seq uint32
}

func open() (*diagConn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_SOCK_DIAG)
	if err != nil {
		return nil, fmt.Errorf("创建 netlink inet_diag 套接字: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("绑定 netlink 套接字: %w", err)
	}
	// 接收带超时：内核不回包时不能让热重启卡死。
	_ = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &unix.Timeval{Sec: int64(recvTimeout / time.Second)})
	_ = unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF, recvBuffer)
	return &diagConn{fd: fd}, nil
}

func (c *diagConn) Close() error { return unix.Close(c.fd) }

func (c *diagConn) nextSeq() uint32 {
	c.seq++
	return c.seq
}

func (c *diagConn) send(message []byte) error {
	if err := unix.Sendto(c.fd, message, 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return fmt.Errorf("发送 netlink 请求: %w", err)
	}
	return nil
}

// dump 发起一次 inet_diag dump 并收齐多段响应。
func (c *diagConn) dump(family uint8, states uint32) ([]diagMsg, error) {
	seq := c.nextSeq()
	if err := c.send(encodeDumpRequest(family, states, seq)); err != nil {
		return nil, err
	}
	buf := make([]byte, recvBuffer)
	var msgs []diagMsg
	for {
		n, _, err := unix.Recvfrom(c.fd, buf, 0)
		if err != nil {
			return nil, fmt.Errorf("列举 TCP 套接字: %w", err)
		}
		done, batch, err := parseDatagram(buf[:n], seq)
		if err != nil {
			return nil, fmt.Errorf("列举 TCP 套接字: %w", err)
		}
		msgs = append(msgs, batch...)
		if done {
			return msgs, nil
		}
	}
}

// destroy 对单个套接字发 SOCK_DESTROY 并等 ACK。
func (c *diagConn) destroy(target diagMsg) error {
	seq := c.nextSeq()
	if err := c.send(encodeDestroyRequest(target, seq)); err != nil {
		return err
	}
	buf := make([]byte, recvBuffer)
	n, _, err := unix.Recvfrom(c.fd, buf, 0)
	if err != nil {
		return fmt.Errorf("读取 SOCK_DESTROY 应答: %w", err)
	}
	done, _, err := parseDatagram(buf[:n], seq)
	if err != nil {
		return err
	}
	if !done {
		return errors.New("SOCK_DESTROY 应答不完整")
	}
	return nil
}

// encodeDiagRequest 组装一条 inet_diag 请求（nlmsghdr + inet_diag_req_v2）。
// idiag_states 是状态位掩码；id 为 struct inet_diag_sockid 原始字节，dump 省略。
func encodeDiagRequest(msgType, flags uint16, seq uint32, family uint8, states uint32, id []byte) []byte {
	message := make([]byte, nlmsgHeaderLen+diagReqLen)
	binary.NativeEndian.PutUint32(message[0:4], uint32(len(message)))
	binary.NativeEndian.PutUint16(message[4:6], msgType)
	binary.NativeEndian.PutUint16(message[6:8], flags)
	binary.NativeEndian.PutUint32(message[8:12], seq)
	message[nlmsgHeaderLen] = family
	message[nlmsgHeaderLen+1] = unix.IPPROTO_TCP
	binary.NativeEndian.PutUint32(message[nlmsgHeaderLen+4:], states)
	copy(message[nlmsgHeaderLen+8:], id)
	return message
}

func encodeDumpRequest(family uint8, states uint32, seq uint32) []byte {
	return encodeDiagRequest(unix.SOCK_DIAG_BY_FAMILY, unix.NLM_F_REQUEST|unix.NLM_F_DUMP, seq, family, states, nil)
}

// encodeDestroyRequest 组装 SOCK_DESTROY：状态掩码只含目标状态，套接字 id
// 原样带回（内核靠它定位连接）。
func encodeDestroyRequest(target diagMsg, seq uint32) []byte {
	return encodeDiagRequest(unix.SOCK_DESTROY, unix.NLM_F_REQUEST|unix.NLM_F_ACK, seq, target.Family, uint32(1)<<target.State, target.ID[:])
}

func align(length int) int { return (length + nlmsgAlignTo - 1) &^ (nlmsgAlignTo - 1) }

// parseDatagram 解析一个 netlink 数据报，返回 dump 是否结束（NLMSG_DONE 或
// NLMSG_ERROR）与其中的 inet_diag_msg。序号不匹配的消息跳过。
func parseDatagram(data []byte, seq uint32) (done bool, msgs []diagMsg, err error) {
	for len(data) >= nlmsgHeaderLen {
		length := int(binary.NativeEndian.Uint32(data[0:4]))
		if length < nlmsgHeaderLen || length > len(data) {
			return false, nil, errors.New("inet_diag 响应报文截断")
		}
		matched := binary.NativeEndian.Uint32(data[8:12]) == seq
		msgType := binary.NativeEndian.Uint16(data[4:6])
		payload := data[nlmsgHeaderLen:length]
		if matched {
			switch msgType {
			case unix.NLMSG_NOOP:
			case unix.NLMSG_DONE:
				return true, msgs, nil
			case unix.NLMSG_ERROR:
				if len(payload) < 4 {
					return false, nil, errors.New("inet_diag 错误应答截断")
				}
				// 载荷是 int32：0 为 ACK，负数为 errno。
				if code := int32(binary.NativeEndian.Uint32(payload[:4])); code != 0 {
					return false, nil, syscall.Errno(-code)
				}
				return true, msgs, nil
			case unix.SOCK_DIAG_BY_FAMILY:
				if len(payload) < diagMsgLen {
					return false, nil, errors.New("inet_diag_msg 截断")
				}
				msgs = append(msgs, parseDiagMsg(payload[:diagMsgLen]))
			}
		}
		data = data[align(length):]
	}
	// 残留不足一个头部的字节属于畸形数据报：必须报错，否则调用方只能等到
	// 接收超时。
	if len(data) > 0 {
		return false, nil, errors.New("inet_diag 响应报文截断")
	}
	return false, msgs, nil
}

// parseDiagMsg 解析 inet_diag_msg：[0:4] 为 family/state/timer/retrans，
// [4:52] 为套接字 id，[68:72] 为 inode。
func parseDiagMsg(payload []byte) diagMsg {
	var msg diagMsg
	msg.Family, msg.State = payload[0], payload[1]
	copy(msg.ID[:], payload[4:4+diagSockIDLen])
	msg.Inode = binary.NativeEndian.Uint32(payload[68:72])
	return msg
}
