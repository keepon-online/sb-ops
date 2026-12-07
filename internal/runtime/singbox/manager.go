package singbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	box "github.com/sagernet/sing-box"
	"github.com/sagernet/sing-box/common/trafficcontrol"
	"github.com/sagernet/sing-box/include"
	"github.com/sagernet/sing-box/option"
	"github.com/sagernet/sing/service"

	"github.com/keepon-online/sb-ops/internal/runtime/socketsever"
)

const Mode = "embedded"

type Status struct {
	State     string
	StartedAt *time.Time
	Version   string
	Reason    string
}

type runtimeInstance interface {
	Start() error
	Close() error
}

type runtimeConstructor func(context.Context, option.Options) (runtimeInstance, error)

// severFunc 销毁指定本地端口上的残留连接，返回销毁条数（见 socketsever）。
type severFunc func(ports socketsever.ListenPorts) (int, error)

type Manager struct {
	mu          sync.Mutex
	instance    runtimeInstance
	current     []byte
	started     *time.Time
	failure     string
	newInstance runtimeConstructor
	sever       severFunc
}

func New(logSinks ...LogSink) *Manager {
	sink := LogSink(nil)
	if len(logSinks) > 0 {
		sink = logSinks[0]
	}
	return &Manager{newInstance: func(ctx context.Context, options option.Options) (runtimeInstance, error) {
		return newRuntimeInstance(ctx, options, sink)
	}, sever: socketsever.DestroyEstablished}
}

func (m *Manager) Check(ctx context.Context, content []byte) error {
	_, err := parse(ctx, content)
	return err
}

func (m *Manager) Apply(ctx context.Context, content []byte) error {
	options, err := parse(ctx, content)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	previous := append([]byte(nil), m.current...)
	// 关闭前记下本进程的 TCP 监听快照：关闭后不再监听、且属于旧配置入站端口
	// 的，就是旧内核的监听端口（见 sweepLeftovers）。
	var before socketsever.ListenPorts
	if m.instance != nil {
		before, _ = socketsever.ListenTCPPorts()
	}
	// A failed close only means the discarded instance shut down uncleanly;
	// proceed with the new configuration rather than leaving the kernel
	// stopped, and fall back to the previous one if the new one cannot start.
	closeErr := m.closeLocked()
	m.sweepLeftoversLocked(previous, before)
	if err := m.startLocked(options, content); err != nil {
		m.failure = err.Error()
		if len(previous) > 0 {
			if rollbackErr := m.startContentLocked(previous); rollbackErr != nil {
				m.failure = fmt.Sprintf("%v; restore previous core: %v", err, rollbackErr)
				return errors.New(m.failure)
			}
		}
		if closeErr != nil {
			m.failure = fmt.Sprintf("%v; close previous core: %v", err, closeErr)
			return errors.New(m.failure)
		}
		return err
	}
	m.failure = ""
	return nil
}

func (m *Manager) Restart(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.current) == 0 {
		return errors.New("嵌入式 sing-box 尚未应用配置")
	}
	content := append([]byte(nil), m.current...)
	before, _ := socketsever.ListenTCPPorts()
	closeErr := m.closeLocked()
	m.sweepLeftoversLocked(content, before)
	if closeErr != nil {
		m.failure = closeErr.Error()
		return closeErr
	}
	if err := m.startContentLocked(content); err != nil {
		m.failure = err.Error()
		return err
	}
	m.failure = ""
	return nil
}

func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	status := Status{Version: version(), Reason: m.failure}
	if m.instance == nil {
		status.State = "stopped"
		return status
	}
	status.State = "running"
	if m.started != nil {
		value := *m.started
		status.StartedAt = &value
	}
	return status
}

func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closeLocked()
}

func (m *Manager) closeLocked() error {
	if m.instance == nil {
		return nil
	}
	err := m.instance.Close()
	m.instance = nil
	m.started = nil
	if isClosedNetworkError(err) {
		return nil
	}
	return err
}

// sweepLeftovers 在旧实例关闭之后、新实例监听之前，销毁旧实例遗留的会话级
// 连接。连接跟踪只登记被路由的流，CloseAllConnections 关不到会话本身——
// gRPC 传输经 h2c Hijack 的连接不受 http.Server.Close 管、sing-mux 会话不经
// ConnectionManager 登记——旧实例关闭后它们原样存活，客户端在其上开的新流
// 全撞已关闭的旧路由器（dns router closed），开多路复用的客户端不自愈
// （2026-12 生产：两条重启前建立的 gRPC 会话分别存活 24h 与 48h+）。
//
// 端口范围 = 旧配置的入站监听端口 ∩ 关闭后不再监听的端口。此时没有内核在
// 监听，这些端口上的已建立连接必然是残留。关闭前取不到快照时无从判定，
// 跳过清理；清理失败不阻断重启——面板非 root 运行（开发机、CI）时属预期。
func (m *Manager) sweepLeftoversLocked(config []byte, before socketsever.ListenPorts) {
	if len(before) == 0 {
		return
	}
	after, err := socketsever.ListenTCPPorts()
	if err != nil {
		slog.Debug("跳过热重启残留连接清理", "error", err)
		return
	}
	destroyed, err := m.sever(leftoverPorts(config, before, after))
	switch {
	case errors.Is(err, socketsever.ErrNotPermitted):
		slog.Debug("跳过热重启残留连接清理", "error", err)
	case err != nil:
		slog.Warn("热重启残留连接清理失败", "error", err)
	case destroyed > 0:
		slog.Info("已切断旧内核遗留的残留连接", "count", destroyed)
	}
}

// leftoverPorts 求需要清理残留连接的端口：旧配置的入站监听端口 ∩ 关闭前在
// 监听、关闭后已不再监听的端口。交集让清理只落在「确实是旧内核在听」的
// 端口上：面板自身的监听（HTTP/TLS/Clash API）从不出现在内核配置里，自然
// 排除；配置里的 UDP 入站没有 TCP 监听，进不了交集。
func leftoverPorts(config []byte, before, after socketsever.ListenPorts) socketsever.ListenPorts {
	ports := socketsever.ListenPorts{}
	for port := range inboundListenPorts(config) {
		if _, wasListening := before[port]; !wasListening {
			continue
		}
		if _, stillListening := after[port]; stillListening {
			continue
		}
		ports[port] = struct{}{}
	}
	return ports
}

// inboundListenPorts 读取已编译内核配置里入站的监听端口。直接按 JSON 形状
// 解析：sing-box 的入站选项是类型联合，逐类型取字段既啰嗦又容易漏。
func inboundListenPorts(config []byte) socketsever.ListenPorts {
	var shape struct {
		Inbounds []struct {
			ListenPort uint16 `json:"listen_port"`
		} `json:"inbounds"`
	}
	if err := json.Unmarshal(config, &shape); err != nil {
		return nil
	}
	ports := socketsever.ListenPorts{}
	for _, inbound := range shape.Inbounds {
		if inbound.ListenPort > 0 {
			ports[inbound.ListenPort] = struct{}{}
		}
	}
	return ports
}

func isClosedNetworkError(err error) bool {
	if err == nil || errors.Is(err, os.ErrClosed) || errors.Is(err, net.ErrClosed) {
		return true
	}
	return strings.Contains(err.Error(), "use of closed network connection")
}

func (m *Manager) startContentLocked(content []byte) error {
	options, err := parse(context.Background(), content)
	if err != nil {
		return err
	}
	return m.startLocked(options, content)
}

// startLocked always builds the instance on a detached context: the kernel
// must outlive the trigger. Creating it with the caller's context (an HTTP
// request from a save handler) cancels every inbound connection the moment
// the handler returns, leaving listeners that accept but abort every
// handshake instantly.
func (m *Manager) startLocked(options option.Options, content []byte) error {
	instance, err := m.newInstance(context.Background(), options)
	if err != nil {
		return fmt.Errorf("创建嵌入式 sing-box: %w", err)
	}
	if err := instance.Start(); err != nil {
		_ = instance.Close()
		// bbolt waits ~10s for the cache-file flock before giving up; the
		// usual holder is another live panel instance (e.g. a restart raced
		// with a slow exit), so name it instead of a bare "timeout".
		if strings.Contains(err.Error(), "initialize cache-file: timeout") {
			return fmt.Errorf("启动嵌入式 sing-box: %w（缓存文件被其他进程占用，可能已有面板实例在运行）", err)
		}
		return fmt.Errorf("启动嵌入式 sing-box: %w", err)
	}
	now := time.Now().UTC()
	m.instance = instance
	m.current = append([]byte(nil), content...)
	m.started = &now
	return nil
}

// boxInstance 给 *box.Box 补热重启的关闭语义：先切断全部被跟踪连接再关内核。
// sing-box 的 ConnectionManager 只在出站拨号侧登记连接，CloseAll 收不到入站
// 方向的客户端 socket——同进程热重启（close→start 换实例）时这些连接挂在
// 已关闭的旧实例上继续被服务，后续域名拨号全报 dns router closed，直到客户
// 端自行重连，表现为每次内核同步让长连接客户端（多路复用的 Clash 系）断流
// 数分钟。trafficcontrol 管理器（Clash API 连接列表与流量计费共用的跟踪）
// 对路由连接双向登记，CloseAllConnections 能真正关掉客户端腿。面板恒设
// PlatformLogWriter，该管理器恒被创建；极端配置下缺失时跳过（退回旧行为）。
//
// 这一步只覆盖被路由的流；会话级连接（gRPC 劫持、sing-mux 会话）由随后的
// sweepLeftovers 按端口兜底销毁——两步合起来才是完整的「切断存量连接」。
type boxInstance struct {
	*box.Box
	ctx context.Context
}

func (b *boxInstance) Close() error {
	if manager := service.PtrFromContext[trafficcontrol.Manager](b.ctx); manager != nil {
		manager.CloseAllConnections()
	}
	return b.Box.Close()
}

func newRuntimeInstance(ctx context.Context, options option.Options, sink LogSink) (runtimeInstance, error) {
	// 上下文单独持有：Close 时还要从服务注册表取回 trafficcontrol 管理器。
	ctx = include.Context(ctx)
	boxOptions := box.Options{Context: ctx, Options: options}
	// With a sink, kernel lines are forwarded to the panel logger in panel
	// format; sing-box's own writer (hardcoded "+0800 2006-01-02 15:04:05"
	// timestamps on stderr) is pointed at the null device so lines are not
	// logged twice. Setting PlatformLogWriter also force-enables sing-box's
	// cache-file and clash-server services in box.New — both are already
	// compiled into the server config unconditionally.
	if sink != nil && options.Log != nil && !options.Log.Disabled {
		if options.Log.Output == "" {
			options.Log.Output = os.DevNull
		}
		boxOptions.PlatformLogWriter = &kernelLogWriter{sink: sink}
	}
	instance, err := box.New(boxOptions)
	if err != nil {
		return nil, err
	}
	return &boxInstance{Box: instance, ctx: ctx}, nil
}

func parse(ctx context.Context, content []byte) (option.Options, error) {
	if len(content) == 0 {
		return option.Options{}, errors.New("嵌入式 sing-box 配置为空")
	}
	var options option.Options
	if err := options.UnmarshalJSONContext(include.Context(ctx), content); err != nil {
		return option.Options{}, fmt.Errorf("解析嵌入式 sing-box 配置: %w", err)
	}
	return options, nil
}

func version() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "embedded"
	}
	for _, dependency := range info.Deps {
		if dependency.Path == "github.com/sagernet/sing-box" {
			return strings.TrimPrefix(dependency.Version, "v")
		}
	}
	return "embedded"
}
