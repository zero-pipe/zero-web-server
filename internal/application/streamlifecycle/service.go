// Package streamlifecycle 是直播流的统一状态机与会话中枢（对齐 WVP-GB28181-pro 模型）。
//
// 真值源与职责（关键，别再把延迟放错层）：
//   - ZLM 负责"有没有观众"和"何时无人观看"——延迟由 ZLM 的 general.streamNoneReaderDelayMS
//     （默认 20s）决定，平台不再自己设 GRACE 计时器。
//   - 平台负责"要不要关"（on_stream_none_reader 决策 close=true/false）与"断流善后"：
//     由 ZLM 先关媒体（因 close=true），触发 on_stream_changed regist=false（流离开），
//     平台在离开事件里补发 SIP BYE / 删拉流代理 / 关 RTP 端口 / 清会话。
//   - 起流并发合并：同一路流串行起流（Lock），并发点播不双 INVITE。
//
// 会话状态：IDLE → STARTING（已认领起流）→ LIVE（ZLM 上报流到达）→（离开/停止）→ 删除。
// 过期保护：流离开只在 status==LIVE 时才善后；STARTING 期间的离开判定为旧流的迟到注销，跳过，
// 避免把刚开始的新会话拆掉。
package streamlifecycle

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	domainasset "zero-web-server/internal/domain/asset"
	"zero-web-server/internal/port"
	applog "zero-web-server/pkg/log"
)

// Status 直播流会话状态。
type Status int

const (
	StatusIdle Status = iota
	StatusStarting
	StatusLive
	StatusClosed
)

func (s Status) String() string {
	switch s {
	case StatusIdle:
		return "IDLE"
	case StatusStarting:
		return "STARTING"
	case StatusLive:
		return "LIVE"
	case StatusClosed:
		return "CLOSED"
	default:
		return "UNKNOWN"
	}
}

// Stopper 按资源断流（由 asset.Service 实现：GB 发 BYE / ONVIF 删代理 / 插件停推拉）。
type Stopper interface {
	StopLive(ctx context.Context, resourceID string) error
}

// ResourceResolver 用通道内码反查统一资源（由 asset 仓储实现）。
type ResourceResolver interface {
	GetResourceByInternalCode(code string) (*domainasset.Resource, error)
}

type session struct {
	app, stream   string
	status        Status
	createTime    time.Time
	createStamp   uint64
	readerCount   int
	mediaServerID string
	sessionID     string
	lastErr       string
	gen           uint64
}

// Service 直播流生命周期中枢。
type Service struct {
	assets  ResourceResolver
	stopper Stopper
	cluster port.MediaCluster

	mu       sync.Mutex
	sessions map[string]*session
	locks    sync.Map // streamKey -> *sync.Mutex（按流串行起流）
	idSeq    atomic.Uint64
}

func NewService(assets ResourceResolver, stopper Stopper, cluster port.MediaCluster) *Service {
	return &Service{
		assets:   assets,
		stopper:  stopper,
		cluster:  cluster,
		sessions: make(map[string]*session),
	}
}

func key(app, stream string) string { return app + "/" + stream }

// Lock 按流串行化起流：返回解锁函数。并发点播同一路流时，第二个请求在此等待，
// 待第一个起流完成后通常直接命中"流已就绪"复用，避免双 INVITE / 反复 AddStreamProxy 互踢。
func (s *Service) Lock(app, stream string) func() {
	v, _ := s.locks.LoadOrStore(key(app, stream), &sync.Mutex{})
	m := v.(*sync.Mutex)
	m.Lock()
	return m.Unlock
}

// BeginStart 认领一次起流：置 STARTING、刷新 createTime 与 sessionID，bump gen。
// 返回 sessionID（分配给本次点播，供前端 stop 时带回）。
func (s *Service) BeginStart(app, stream string) string {
	k := key(app, stream)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(k)
	e.gen++
	e.createTime = time.Now()
	if e.status != StatusLive {
		e.status = StatusStarting
		e.sessionID = s.newID()
	}
	if e.sessionID == "" {
		e.sessionID = s.newID()
	}
	return e.sessionID
}

// MarkLive 起流调用方已知流就绪（复用了现成流）：置 LIVE。
func (s *Service) MarkLive(app, stream string) {
	k := key(app, stream)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(k)
	e.gen++
	e.status = StatusLive
	if e.sessionID == "" {
		e.sessionID = s.newID()
	}
}

// OnArrival ZLM 上报流到达（on_stream_changed regist=true）：置 LIVE，记录流实例 createStamp 与读者数。
func (s *Service) OnArrival(app, stream string, createStamp uint64, readerCount int) {
	k := key(app, stream)
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.entry(k)
	e.gen++
	e.status = StatusLive
	e.createStamp = createStamp
	e.readerCount = readerCount
	if e.sessionID == "" {
		e.sessionID = s.newID()
	}
}

// ShouldCloseNoneReader 无人观看决策（不自行计时、不断流，只回给 ZLM 是否关）：
// 下载流 / 录像中 → 不关；否则返回 streamOnDemand（与 WVP 同口径：按需则关）。
func (s *Service) ShouldCloseNoneReader(app, stream string, recording bool, streamOnDemand bool) bool {
	if strings.HasSuffix(stream, "_download") {
		return false
	}
	if recording {
		return false
	}
	s.mu.Lock()
	_, ok := s.sessions[key(app, stream)]
	s.mu.Unlock()
	if !ok {
		// 无平台会话（可能是外部推流/手动代理），交给通用逻辑，不在本处强关。
		return false
	}
	return streamOnDemand
}

// OnDeparture ZLM 上报流离开（on_stream_changed regist=false）：若当前会话确实 LIVE，则执行断流善后
// 并返回 true；STARTING（旧流迟到注销）/ 无会话 / 已关闭 → 跳过返回 false。
func (s *Service) OnDeparture(ctx context.Context, app, stream string) bool {
	k := key(app, stream)
	s.mu.Lock()
	e, ok := s.sessions[k]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if e.status != StatusLive {
		// STARTING：几乎必然是旧流的迟到注销，跳过以免拆掉新会话。
		delete(s.sessions, k)
		applog.Infof("[lifecycle] %s 离开事件在 %s 状态，判定旧会话迟到注销，跳过善后", k, e.status)
		s.mu.Unlock()
		return false
	}
	// 成功善后：先摘除会话，避免并发重复。
	delete(s.sessions, k)
	s.mu.Unlock()

	s.teardown(ctx, app, stream, "departure")
	return true
}

// BeginStop 标记一路流"主动停止"（显式 stop / 各协议 StopPlay 入口调用）：摘除会话，
// 使随后 ZLM 的离开事件不再重复善后（避免双重 BYE）。
func (s *Service) BeginStop(app, stream string) {
	k := key(app, stream)
	s.mu.Lock()
	if e, ok := s.sessions[k]; ok {
		e.gen++
	}
	delete(s.sessions, k)
	s.mu.Unlock()
}

// teardown 断流善后（媒体已由 ZLM 关或主动停）：按资源断流 + 关 RTP 端口 + 解绑。
func (s *Service) teardown(ctx context.Context, app, stream, reason string) {
	var stopErr error
	if rid := s.resolveResourceID(stream); rid != "" && s.stopper != nil {
		stopErr = s.stopper.StopLive(ctx, rid)
	} else {
		stopErr = fmt.Errorf("无法反查资源（stream=%s）", stream)
	}
	if s.cluster != nil {
		if node, err := s.cluster.ResolveForStream(ctx, app, stream, "auto"); err == nil && node != nil {
			if cerr := node.CloseRtpServer(ctx, app, stream); cerr != nil {
				applog.Debugf("[lifecycle] closeRtpServer %s/%s: %v", app, stream, cerr)
			}
		}
		s.cluster.UnbindStream(app, stream)
	}
	if stopErr != nil {
		applog.Warnf("[lifecycle] 断流善后 stream=%s reason=%s 设备侧返回: %v", stream, reason, stopErr)
	} else {
		applog.Infof("[lifecycle] 断流善后完成 stream=%s reason=%s", stream, reason)
	}
}

// Snapshot 会话快照（供 /live/state 观测）。
type Snapshot struct {
	State       string `json:"state"`
	Ready       bool   `json:"ready"`
	SessionID   string `json:"sessionId"`
	ReaderCount int    `json:"readerCount"`
	CreateStamp uint64 `json:"createStamp"`
	LastError   string `json:"lastError"`
}

// Snapshot 返回会话状态快照；无会话时 State=IDLE。
func (s *Service) Snapshot(app, stream string) Snapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.sessions[key(app, stream)]
	if !ok {
		return Snapshot{State: StatusIdle.String()}
	}
	return Snapshot{
		State:       e.status.String(),
		Ready:       e.status == StatusLive,
		SessionID:   e.sessionID,
		ReaderCount: e.readerCount,
		CreateStamp: e.createStamp,
		LastError:   e.lastErr,
	}
}

func (s *Service) entry(k string) *session {
	e, ok := s.sessions[k]
	if !ok {
		e = &session{status: StatusIdle}
		if i := strings.IndexByte(k, '/'); i >= 0 {
			e.app, e.stream = k[:i], k[i+1:]
		}
		s.sessions[k] = e
	}
	return e
}

func (s *Service) newID() string {
	return fmt.Sprintf("s%d-%d", time.Now().UnixNano(), s.idSeq.Add(1))
}

// resolveResourceID 用流名反查统一资源 id：stream=<设备内码>_<通道内码>（首个下划线切分）。
func (s *Service) resolveResourceID(stream string) string {
	if s.assets == nil {
		return ""
	}
	stream = strings.TrimSuffix(stream, "_playback")
	stream = strings.TrimSuffix(stream, "_download")
	parts := strings.SplitN(stream, "_", 2)
	if len(parts) != 2 || parts[1] == "" {
		return ""
	}
	res, err := s.assets.GetResourceByInternalCode(parts[1])
	if err != nil || res == nil {
		return ""
	}
	return res.ID
}
