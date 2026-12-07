package singbox

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"os"
	"testing"
	"time"

	"github.com/keepon-online/sb-ops/internal/runtime/socketsever"
)

func TestInboundListenPorts(t *testing.T) {
	config := []byte(`{"inbounds":[{"type":"vless","listen_port":10001},{"type":"hysteria2","listen_port":10003},
		{"type":"tun","listen_port":0}],"route":{"final":"direct"}}`)
	ports := inboundListenPorts(config)
	if len(ports) != 2 {
		t.Fatalf("inboundListenPorts = %v, want {10001 10003}（TUN 的 0 端口不计）", ports)
	}
	for _, want := range []uint16{10001, 10003} {
		if _, ok := ports[want]; !ok {
			t.Fatalf("inboundListenPorts 缺少 %d: %v", want, ports)
		}
	}
	if ports := inboundListenPorts([]byte(`{"inbounds":[`)); ports != nil {
		t.Fatalf("畸形配置应返回 nil: %v", ports)
	}
}

func TestLeftoverPorts(t *testing.T) {
	config := []byte(`{"inbounds":[{"type":"vless","listen_port":10001},{"type":"hysteria2","listen_port":10003},
		{"type":"vmess","listen_port":10010}]}`)
	// 关闭前：面板自己的监听 + 入站 10001/10010 在听；UDP 入站 10003 没有
	// TCP 监听，不在其中。关闭后面板自己的监听仍在，10010 被同进程另一个
	// 监听占着（极端场景）——只有 10001 是旧内核留下的。
	before := socketsever.ListenPorts{8030: {}, 443: {}, 10001: {}, 10010: {}}
	after := socketsever.ListenPorts{8030: {}, 443: {}, 10010: {}}
	ports := leftoverPorts(config, before, after)
	if len(ports) != 1 {
		t.Fatalf("leftoverPorts = %v, want {10001}", ports)
	}
	if _, ok := ports[10001]; !ok {
		t.Fatalf("leftoverPorts 缺少 10001: %v", ports)
	}
	// 关闭前取不到快照、或配置里的端口没在监听：不清理任何端口。
	if ports := leftoverPorts(config, nil, after); len(ports) != 0 {
		t.Fatalf("无关闭前快照时应为空: %v", ports)
	}
	if ports := leftoverPorts([]byte("not json"), before, after); len(ports) != 0 {
		t.Fatalf("配置不可解析时应为空: %v", ports)
	}
}

// TestSweepTargetsOnlyClosedKernelPorts 用桩替换销毁动作，钉死传给销毁的端口
// 集合：恰为「旧内核在听、关闭后不再监听」的入站端口，面板进程自己的监听
// （这里是同进程的普通监听）不在其中。
func TestSweepTargetsOnlyClosedKernelPorts(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve inbound port: %v", err)
	}
	inboundPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()
	// 同进程的另一个监听：一直在听，不属于内核配置，不得被清理。
	bystander, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen bystander: %v", err)
	}
	defer bystander.Close()

	config := fmt.Sprintf(`{
		"log": {"level": "error"},
		"inbounds": [{"type": "mixed", "tag": "in", "listen": "127.0.0.1", "listen_port": %d}],
		"outbounds": [{"type": "direct", "tag": "direct"}],
		"route": {"final": "direct"}
	}`, inboundPort)

	var sweeps []socketsever.ListenPorts
	manager := New(func(level, message string) {})
	manager.sever = func(ports socketsever.ListenPorts) (int, error) {
		sweeps = append(sweeps, ports)
		return 0, nil
	}
	t.Cleanup(func() { _ = manager.Close() })
	if err := manager.Apply(context.Background(), []byte(config)); err != nil {
		t.Fatalf("apply first configuration: %v", err)
	}
	// 首次应用没有旧实例：不应触发清理。
	if len(sweeps) != 0 {
		t.Fatalf("首次应用不应触发清理: %v", sweeps)
	}
	if err := manager.Apply(context.Background(), []byte(config)); err != nil {
		t.Fatalf("re-apply configuration: %v", err)
	}
	if len(sweeps) != 1 {
		t.Fatalf("换实例后的清理次数 = %d, want 1", len(sweeps))
	}
	if len(sweeps[0]) != 1 {
		t.Fatalf("换实例后的清理端口 = %v, want 仅入站端口 %d", sweeps[0], inboundPort)
	}
	if _, ok := sweeps[0][uint16(inboundPort)]; !ok {
		t.Fatalf("清理端口缺少入站端口 %d: %v", inboundPort, sweeps[0])
	}
	if err := manager.Restart(context.Background()); err != nil {
		t.Fatalf("restart: %v", err)
	}
	if len(sweeps) != 2 || len(sweeps[1]) != 1 {
		t.Fatalf("Restart 后的清理端口 = %v, want 仅入站端口", sweeps[1:])
	}
	if _, ok := sweeps[1][uint16(inboundPort)]; !ok {
		t.Fatalf("Restart 后的清理端口缺少入站端口 %d: %v", inboundPort, sweeps[1])
	}
}

// TestApplySeversUntrackedGRPCSession 钉死热重启的完整切断语义：连接跟踪
// 登记不到的会话级连接也必须被切断。gRPC 传输（v2raygrpclite）经 x/net h2c
// 的 prior-knowledge 路径 Hijack 连接——http.Server.Close 不管已劫持连接，
// CloseAllConnections 也只关得到被路由的流；一条只握手、不开任何流的
// HTTP/2 会话两步都关不到，2026-12 线上就这样在重启后存活了 48 小时。
func TestApplySeversUntrackedGRPCSession(t *testing.T) {
	requireSocketDestroyPermission(t)
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve inbound port: %v", err)
	}
	inboundPort := probe.Addr().(*net.TCPAddr).Port
	_ = probe.Close()

	manager := New(func(level, message string) {})
	t.Cleanup(func() { _ = manager.Close() })
	config := grpcTLSConfig(t, inboundPort)
	if err := manager.Apply(context.Background(), config); err != nil {
		t.Fatalf("apply first configuration: %v", err)
	}
	session := openHijackedGRPCSession(t, inboundPort)

	if err := manager.Apply(context.Background(), config); err != nil {
		t.Fatalf("re-apply configuration: %v", err)
	}
	if status := manager.Status(); status.State != "running" {
		t.Fatalf("Status() = %#v, want running", status)
	}
	// 服务端首批帧可能还有残留缓冲：一直读到出错为止，出错的必须是连接
	// 被关闭（EOF/RST），而不是读超时。观察窗 10s 同上面的换实例测试。
	assertSevered(t, session, "被劫持的 gRPC 会话")
	_ = session.Close()

	// 新实例健康：同样的握手照常成功。
	fresh := openHijackedGRPCSession(t, inboundPort)
	_ = fresh.Close()
}

// assertSevered 持续读取直到出错，断言出错原因是连接被关闭而不是读超时。
func assertSevered(t *testing.T, conn net.Conn, label string) {
	t.Helper()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 4096)
	for {
		_, err := conn.Read(buf)
		if err == nil {
			continue
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s 未被切断（读超时）: %v", label, err)
		}
		return
	}
}

// openHijackedGRPCSession 与 gRPC 入站建立一条 HTTP/2 prior-knowledge 会话：
// 发完前言与空 SETTINGS 帧即被服务端 Hijack。服务端的首批帧（SETTINGS/ACK）
// 读干净后返回，之后的读才反映连接本身的状态。
func openHijackedGRPCSession(t *testing.T, port int) *tls.Conn {
	t.Helper()
	raw, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 5*time.Second)
	if err != nil {
		t.Fatalf("dial gRPC inbound: %v", err)
	}
	conn := tls.Client(raw, &tls.Config{InsecureSkipVerify: true, NextProtos: []string{"h2"}}) //nolint:gosec // 测试用自签证书
	handshakeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := conn.HandshakeContext(handshakeCtx); err != nil {
		_ = conn.Close()
		t.Fatalf("TLS handshake: %v", err)
	}
	if _, err := conn.Write([]byte("PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n")); err != nil {
		_ = conn.Close()
		t.Fatalf("write HTTP/2 preface: %v", err)
	}
	if _, err := conn.Write([]byte{0, 0, 0, 0x4, 0, 0, 0, 0, 0}); err != nil {
		_ = conn.Close()
		t.Fatalf("write empty SETTINGS: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := conn.Read(make([]byte, 1)); err != nil {
		_ = conn.Close()
		t.Fatalf("读取服务端首帧（会话未建立）: %v", err)
	}
	_ = conn.SetReadDeadline(time.Time{})
	return conn
}

// grpcTLSConfig 生成带自签证书的 VLESS + gRPC 入站配置。
func grpcTLSConfig(t *testing.T, port int) []byte {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: "localhost"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	config := map[string]any{
		"log": map[string]any{"level": "error"},
		"inbounds": []map[string]any{{
			"type": "vless", "tag": "grpc-in", "listen": "127.0.0.1", "listen_port": port,
			"users": []map[string]string{{"uuid": "11111111-1111-1111-1111-111111111111"}},
			"tls": map[string]any{
				"enabled":     true,
				"certificate": []string{string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))},
				"key":         []string{string(pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}))},
			},
			"transport": map[string]any{"type": "grpc", "service_name": "tun"},
		}},
		"outbounds": []map[string]any{{"type": "direct", "tag": "direct"}},
		"route":     map[string]any{"final": "direct"},
	}
	raw, err := json.Marshal(config)
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	return raw
}

// requireSocketDestroyPermission 探测 SOCK_DESTROY 是否被允许；无 CAP_NET_ADMIN
// （普通开发机、CI runner）时跳过依赖它的测试。
func requireSocketDestroyPermission(t *testing.T) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen probe: %v", err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			close(accepted)
			return
		}
		accepted <- conn
	}()
	client, err := net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatalf("dial probe: %v", err)
	}
	defer client.Close()
	server := <-accepted
	if server == nil {
		t.Fatal("probe connection was not accepted")
	}
	defer server.Close()
	port := uint16(listener.Addr().(*net.TCPAddr).Port)
	if _, err := socketsever.DestroyEstablished(socketsever.ListenPorts{port: {}}); errors.Is(err, socketsever.ErrNotPermitted) {
		t.Skipf("需要 CAP_NET_ADMIN（SOCK_DESTROY）: %v", err)
	} else if err != nil {
		t.Fatalf("探测销毁权限: %v", err)
	}
}
