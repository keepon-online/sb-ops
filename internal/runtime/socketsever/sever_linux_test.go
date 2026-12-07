//go:build linux

package socketsever

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func nlMessage(msgType, flags uint16, seq uint32, payload []byte) []byte {
	message := make([]byte, nlmsgHeaderLen+align(len(payload)))
	binary.NativeEndian.PutUint32(message[0:4], uint32(nlmsgHeaderLen+len(payload)))
	binary.NativeEndian.PutUint16(message[4:6], msgType)
	binary.NativeEndian.PutUint16(message[6:8], flags)
	binary.NativeEndian.PutUint32(message[8:12], seq)
	copy(message[nlmsgHeaderLen:], payload)
	return message
}

func diagPayload(family, state uint8, port uint16, inode uint32) []byte {
	payload := make([]byte, diagMsgLen)
	payload[0], payload[1] = family, state
	binary.BigEndian.PutUint16(payload[4:6], port)
	binary.NativeEndian.PutUint32(payload[68:72], inode)
	return payload
}

func errnoPayload(errno unix.Errno) []byte {
	payload := make([]byte, 4)
	binary.NativeEndian.PutUint32(payload, uint32(int32(-errno)))
	return payload
}

func TestEncodeDiagRequest(t *testing.T) {
	dump := encodeDumpRequest(unix.AF_INET6, uint32(1)<<tcpListen, 7)
	if len(dump) != nlmsgHeaderLen+diagReqLen {
		t.Fatalf("报文长度 = %d, want %d", len(dump), nlmsgHeaderLen+diagReqLen)
	}
	if got := binary.NativeEndian.Uint32(dump[0:4]); got != uint32(len(dump)) {
		t.Fatalf("nlmsg_len = %d, want %d", got, len(dump))
	}
	if got := binary.NativeEndian.Uint16(dump[4:6]); got != unix.SOCK_DIAG_BY_FAMILY {
		t.Fatalf("nlmsg_type = %#x, want SOCK_DIAG_BY_FAMILY", got)
	}
	if got := binary.NativeEndian.Uint16(dump[6:8]); got != unix.NLM_F_REQUEST|unix.NLM_F_DUMP {
		t.Fatalf("nlmsg_flags = %#x, want REQUEST|DUMP", got)
	}
	if got := binary.NativeEndian.Uint32(dump[8:12]); got != 7 {
		t.Fatalf("seq = %d, want 7", got)
	}
	if dump[nlmsgHeaderLen] != unix.AF_INET6 || dump[nlmsgHeaderLen+1] != unix.IPPROTO_TCP {
		t.Fatalf("family/protocol = %d/%d, want AF_INET6/IPPROTO_TCP", dump[nlmsgHeaderLen], dump[nlmsgHeaderLen+1])
	}
	if got := binary.NativeEndian.Uint32(dump[nlmsgHeaderLen+4:]); got != uint32(1)<<tcpListen {
		t.Fatalf("idiag_states = %#x, want 1<<TCP_LISTEN", got)
	}

	target := diagMsg{Family: unix.AF_INET, State: tcpEstablished, Inode: 42}
	binary.BigEndian.PutUint16(target.ID[0:2], 10009)
	destroy := encodeDestroyRequest(target, 9)
	if got := binary.NativeEndian.Uint16(destroy[4:6]); got != unix.SOCK_DESTROY {
		t.Fatalf("nlmsg_type = %#x, want SOCK_DESTROY", got)
	}
	if got := binary.NativeEndian.Uint16(destroy[6:8]); got != unix.NLM_F_REQUEST|unix.NLM_F_ACK {
		t.Fatalf("nlmsg_flags = %#x, want REQUEST|ACK", got)
	}
	if got := binary.NativeEndian.Uint32(destroy[nlmsgHeaderLen+4:]); got != uint32(1)<<tcpEstablished {
		t.Fatalf("idiag_states = %#x, want 1<<TCP_ESTABLISHED", got)
	}
	if !bytes.Equal(destroy[nlmsgHeaderLen+8:], target.ID[:]) {
		t.Fatalf("套接字 id 未原样带回: %x", destroy[nlmsgHeaderLen+8:])
	}
}

func TestParseDatagram(t *testing.T) {
	var data []byte
	data = append(data, nlMessage(unix.NLMSG_NOOP, 0, 1, nil)...)
	data = append(data, nlMessage(unix.SOCK_DIAG_BY_FAMILY, 2, 1, diagPayload(unix.AF_INET, tcpEstablished, 10009, 11))...)
	data = append(data, nlMessage(unix.SOCK_DIAG_BY_FAMILY, 2, 1, diagPayload(unix.AF_INET6, tcpListen, 443, 12))...)
	data = append(data, nlMessage(unix.NLMSG_DONE, 0, 1, make([]byte, 4))...)
	done, msgs, err := parseDatagram(data, 1)
	if err != nil || !done || len(msgs) != 2 {
		t.Fatalf("parseDatagram = %v, %d 条, err=%v", done, len(msgs), err)
	}
	if msgs[0].Family != unix.AF_INET || msgs[0].State != tcpEstablished || msgs[0].localPort() != 10009 || msgs[0].Inode != 11 {
		t.Fatalf("msg[0] = %+v port=%d", msgs[0], msgs[0].localPort())
	}
	if msgs[1].Family != unix.AF_INET6 || msgs[1].State != tcpListen || msgs[1].localPort() != 443 || msgs[1].Inode != 12 {
		t.Fatalf("msg[1] = %+v port=%d", msgs[1], msgs[1].localPort())
	}

	// 多段 dump 的中间数据报：未结束也合法。
	done, partial, err := parseDatagram(data[:len(data)-nlmsgHeaderLen-align(4)], 1)
	if err != nil || done || len(partial) != 2 {
		t.Fatalf("中间数据报 done=%v 条数=%d err=%v", done, len(partial), err)
	}
	// ACK 与错误应答。
	if done, _, err = parseDatagram(nlMessage(unix.NLMSG_ERROR, 0, 3, make([]byte, 4)), 3); err != nil || !done {
		t.Fatalf("ACK: done=%v err=%v", done, err)
	}
	if _, _, err = parseDatagram(nlMessage(unix.NLMSG_ERROR, 0, 3, errnoPayload(unix.EPERM)), 3); !errors.Is(err, unix.EPERM) {
		t.Fatalf("错误应答 err=%v, want EPERM", err)
	}
	// 序号不匹配的消息跳过；截断的报文报错。
	if done, _, err = parseDatagram(nlMessage(unix.NLMSG_DONE, 0, 4, make([]byte, 4)), 3); err != nil || done {
		t.Fatalf("序号不匹配 done=%v err=%v", done, err)
	}
	if _, _, err = parseDatagram([]byte{0xff, 0xff, 0xff}, 3); err == nil {
		t.Fatal("截断报文应报错")
	}
}

func TestSelectTargetsAndListenPorts(t *testing.T) {
	msgs := []diagMsg{
		{Family: unix.AF_INET, State: tcpEstablished, Inode: 1},
		{Family: unix.AF_INET, State: tcpEstablished, Inode: 2},  // 端口不命中
		{Family: unix.AF_INET6, State: tcpEstablished, Inode: 9}, // 非本进程
		{Family: unix.AF_INET, State: tcpListen, Inode: 1},       // 非已建立
	}
	binary.BigEndian.PutUint16(msgs[0].ID[0:2], 10009)
	binary.BigEndian.PutUint16(msgs[1].ID[0:2], 10010)
	binary.BigEndian.PutUint16(msgs[2].ID[0:2], 10009)
	binary.BigEndian.PutUint16(msgs[3].ID[0:2], 10009)
	own := map[uint32]struct{}{1: {}, 2: {}, 4: {}}

	targets := selectTargets(msgs, ListenPorts{10009: {}}, own)
	if len(targets) != 1 || targets[0].Inode != 1 {
		t.Fatalf("selectTargets = %+v, want 仅 inode 1", targets)
	}
	if targets := selectTargets(msgs, ListenPorts{10009: {}, 10010: {}}, own); len(targets) != 2 {
		t.Fatalf("多端口 selectTargets = %+v, want 2 条", targets)
	}
	if targets := selectTargets(msgs, nil, own); len(targets) != 0 {
		t.Fatalf("空端口集合应无目标: %+v", targets)
	}

	ports := selectListenPorts(msgs, own)
	if len(ports) != 1 {
		t.Fatalf("selectListenPorts = %v, want {10009}", ports)
	}
	if _, ok := ports[10009]; !ok {
		t.Fatalf("监听端口 = %v, want 10009", ports)
	}
}

func TestSocketInode(t *testing.T) {
	for _, tc := range []struct {
		target string
		inode  uint32
		ok     bool
	}{
		{"socket:[123]", 123, true},
		{"socket:[0]", 0, true},
		{"socket:[]", 0, false},
		{"socket:[12a]", 0, false},
		{"socket:[1]x", 0, false},
		{"/tmp/file", 0, false},
		{"pipe:[7]", 0, false},
	} {
		inode, ok := socketInode(tc.target)
		if ok != tc.ok || (ok && inode != tc.inode) {
			t.Fatalf("socketInode(%q) = %d, %v; want %d, %v", tc.target, inode, ok, tc.inode, tc.ok)
		}
	}
}

func TestDestroyEstablishedSkipsEmptyPorts(t *testing.T) {
	if destroyed, err := DestroyEstablished(nil); destroyed != 0 || err != nil {
		t.Fatalf("空端口集合: %d, %v; want 0, nil", destroyed, err)
	}
}

type echoPair struct {
	Port   uint16
	Client net.Conn
	Server net.Conn // 被接入的一侧，本地端口即监听端口
}

// startEchoPair 起一个回环监听并接入一条连接，两端都由测试进程持有。
func startEchoPair(t *testing.T, address string) echoPair {
	t.Helper()
	listener, err := net.Listen("tcp", address)
	if err != nil {
		t.Fatalf("listen %s: %v", address, err)
	}
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn
		go func() { _, _ = io.Copy(conn, conn) }()
	}()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		listener.Close()
		t.Fatalf("dial %s: %v", listener.Addr(), err)
	}
	server := <-accepted
	if server == nil {
		listener.Close()
		t.Fatal("连接未被接入")
	}
	t.Cleanup(func() { listener.Close(); client.Close(); server.Close() })
	return echoPair{Port: uint16(listener.Addr().(*net.TCPAddr).Port), Client: client, Server: server}
}

// assertSevered 断言连接已被对端关闭（读到 EOF/RST），而不是读超时。
func assertSevered(t *testing.T, conn net.Conn, label string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, err := conn.Read(make([]byte, 1)); err == nil {
		t.Fatalf("%s 仍可读（读到 %d 字节）：未被切断", label, n)
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("%s 未被切断（读超时）: %v", label, err)
	}
}

// assertAlive 断言连接仍可往返。
func assertAlive(t *testing.T, conn net.Conn, label string) {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Write([]byte("ping")); err != nil {
		t.Fatalf("%s 写入失败: %v", label, err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
		t.Fatalf("%s 回读失败: %v", label, err)
	}
}

// requireDestroyPermission 探测 SOCK_DESTROY 是否被允许；无 CAP_NET_ADMIN
// （普通开发机、CI runner）时跳过测试。探测本身会切断用于探测的连接。
func requireDestroyPermission(t *testing.T) {
	t.Helper()
	pair := startEchoPair(t, "127.0.0.1:0")
	if _, err := DestroyEstablished(ListenPorts{pair.Port: {}}); errors.Is(err, ErrNotPermitted) {
		t.Skipf("需要 CAP_NET_ADMIN（SOCK_DESTROY）: %v", err)
	} else if err != nil {
		t.Fatalf("探测销毁权限: %v", err)
	}
}

func TestListenTCPPortsIncludesOwnListeners(t *testing.T) {
	v4 := startEchoPair(t, "127.0.0.1:0")
	ports, err := ListenTCPPorts()
	if err != nil {
		t.Fatalf("ListenTCPPorts: %v", err)
	}
	if _, ok := ports[v4.Port]; !ok {
		t.Fatalf("本进程 IPv4 监听端口 %d 未出现: %v", v4.Port, ports)
	}
	if listener, err := net.Listen("tcp", "[::]:0"); err == nil {
		defer listener.Close()
		ports, err = ListenTCPPorts()
		if err != nil {
			t.Fatalf("ListenTCPPorts: %v", err)
		}
		if _, ok := ports[uint16(listener.Addr().(*net.TCPAddr).Port)]; !ok {
			t.Fatalf("本进程 IPv6 监听端口未出现: %v", ports)
		}
	}
}

func TestDestroyEstablishedSeversOnlyTargetPort(t *testing.T) {
	requireDestroyPermission(t)
	target := startEchoPair(t, "127.0.0.1:0")
	control := startEchoPair(t, "127.0.0.1:0")

	destroyed, err := DestroyEstablished(ListenPorts{target.Port: {}})
	if err != nil {
		t.Fatalf("DestroyEstablished: %v", err)
	}
	if destroyed != 1 {
		t.Fatalf("销毁条数 = %d, want 1（仅被接入的一侧本地端口命中）", destroyed)
	}
	assertSevered(t, target.Client, "目标连接客户端侧")
	assertSevered(t, target.Server, "目标连接服务端侧")
	assertAlive(t, control.Client, "对照连接")
}

func TestDestroyEstablishedCoversIPv6(t *testing.T) {
	requireDestroyPermission(t)
	if !loopbackV6Available() {
		t.Skip("IPv6 回环不可用")
	}
	pair := startEchoPair(t, "[::1]:0")

	destroyed, err := DestroyEstablished(ListenPorts{pair.Port: {}})
	if err != nil {
		t.Fatalf("DestroyEstablished: %v", err)
	}
	if destroyed != 1 {
		t.Fatalf("IPv6 销毁条数 = %d, want 1", destroyed)
	}
	assertSevered(t, pair.Server, "IPv6 目标连接服务端侧")
}

func loopbackV6Available() bool {
	listener, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		return false
	}
	_ = listener.Close()
	return true
}

// TestDestroyEstablishedLeavesOtherProcessSocketsAlone 钉死归属过滤：另一
// 个进程在同一端口号上的监听与已接入连接不能被误伤。
func TestDestroyEstablishedLeavesOtherProcessSocketsAlone(t *testing.T) {
	requireDestroyPermission(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHelperProcess$", "-test.timeout=2m")
	cmd.Env = append(os.Environ(), "SB_OPS_SOCKET_HELPER=1")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatalf("stdout pipe: %v", err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })

	port, err := readHelperPort(stdout)
	if err != nil {
		t.Fatalf("helper 未报告监听端口: %v (stderr: %s)", err, stderr.String())
	}
	client, err := net.Dial("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port))))
	if err != nil {
		t.Fatalf("dial helper: %v", err)
	}
	defer client.Close()

	destroyed, err := DestroyEstablished(ListenPorts{port: {}})
	if err != nil {
		t.Fatalf("DestroyEstablished: %v", err)
	}
	if destroyed != 0 {
		t.Fatalf("销毁条数 = %d, want 0（该端口上的连接属于另一进程）", destroyed)
	}
	assertAlive(t, client, "通往辅助进程的连接")
}

// readHelperPort 读取辅助进程打印在 stdout 第一行的监听端口。
func readHelperPort(stdout io.Reader) (uint16, error) {
	scanner := bufio.NewScanner(stdout)
	for scanner.Scan() {
		if port, err := strconv.ParseUint(scanner.Text(), 10, 16); err == nil {
			return uint16(port), nil
		}
	}
	return 0, fmt.Errorf("stdout 结束: %v", scanner.Err())
}

// TestHelperProcess 充当「同机另一进程」：在回环上监听并回显，端口打到 stdout。
func TestHelperProcess(t *testing.T) {
	if os.Getenv("SB_OPS_SOCKET_HELPER") != "1" {
		t.Skip("仅作为子进程辅助程序运行")
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, "helper listen:", err)
		os.Exit(2)
	}
	fmt.Println(listener.Addr().(*net.TCPAddr).Port)
	for {
		conn, err := listener.Accept()
		if err != nil {
			os.Exit(0)
		}
		go func() { _, _ = io.Copy(conn, conn); _ = conn.Close() }()
	}
}
