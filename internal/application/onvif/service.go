package onvifapp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"zero-web-server/internal/application/streamlifecycle"
	domainonvif "zero-web-server/internal/domain/onvif"
	domainptz "zero-web-server/internal/domain/ptz"
	"zero-web-server/internal/domain/shared"
	"zero-web-server/internal/mediaurl"
	"zero-web-server/internal/onvifcli"
	"zero-web-server/internal/port"
	applog "zero-web-server/pkg/log"

	onviflib "zero-web-server/3rdpart/onvif-go"
)

type Service struct {
	devices   domainonvif.DeviceRepository
	channels  domainonvif.ChannelRepository
	factory   port.ONVIFFactory
	media     port.MediaCluster
	serverID  string
	proxyKeys sync.Map // stream -> ZMS addStreamProxy key

	// lifecycle 直播流状态机（无人观看 GRACE 断流 / 起流合并锁）。可为 nil。
	lifecycle *streamlifecycle.Service

	// 事件订阅（见 events.go）：每台设备一个 PullPoint 拉取协程。
	evMu      sync.Mutex
	evSubs    map[int64]context.CancelFunc
	eventSink EventSink

	// 心跳：周期探活探测到可达时写保活时间戳（未注入则为空操作）。
	keepalive KeepalivePusher

	// mu 保护 eventSink 的读写（SetEventSink 可能在运行期被调用）。
	mu sync.Mutex
}

// KeepalivePusher 记录设备保活时间戳（Redis 实现）。
type KeepalivePusher interface {
	PushKeepalive(ctx context.Context, deviceID string, ts int64) error
}

func NewService(
	devices domainonvif.DeviceRepository,
	channels domainonvif.ChannelRepository,
	factory port.ONVIFFactory,
	media port.MediaCluster,
	serverID string,
) *Service {
	return &Service{
		devices:  devices,
		channels: channels,
		factory:  factory,
		media:    media,
		serverID: serverID,
		evSubs:   map[int64]context.CancelFunc{},
	}
}

// SetLifecycle 注入直播流状态机（无人观看 GRACE 断流 / 起流合并锁）。
func (s *Service) SetLifecycle(lc *streamlifecycle.Service) {
	s.lifecycle = lc
}

func (s *Service) Discover(ctx context.Context, timeoutSec int) ([]*domainonvif.DiscoveredDevice, error) {
	found, err := onvifcli.Discover(ctx, timeoutSec)
	if err != nil {
		return nil, err
	}

	result := make([]*domainonvif.DiscoveredDevice, 0, len(found))
	for _, d := range found {
		endpoint := d.GetDeviceEndpoint()
		host, port, _, _ := onvifcli.ParseEndpoint(endpoint)
		result = append(result, &domainonvif.DiscoveredDevice{
			Name:     d.GetName(),
			IP:       host,
			Port:     port,
			Endpoint: endpoint,
			Location: d.GetLocation(),
		})
	}
	return result, nil
}

type AddDeviceRequest struct {
	Name       string `json:"name"`
	Vendor     string `json:"vendor"`
	DeviceType string `json:"deviceType"`
	IP         string `json:"ip"`
	Port       int    `json:"port"`
	Username   string `json:"username"`
	Password   string `json:"password"`
	Endpoint   string `json:"endpoint"`
}

func (s *Service) AddDevice(ctx context.Context, req AddDeviceRequest) (*domainonvif.Device, error) {
	endpoint := req.Endpoint
	host := req.IP
	port := req.Port

	if endpoint == "" {
		if port <= 0 {
			port = 80
		}
		endpoint = fmt.Sprintf("http://%s:%d/onvif/device_service", host, port)
	} else {
		var err error
		host, port, endpoint, err = onvifcli.ParseEndpoint(endpoint)
		if err != nil {
			return nil, err
		}
	}

	exists, err := s.devices.ExistsByIPPort(ctx, host, port)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, fmt.Errorf("设备 %s:%d 已存在", host, port)
	}

	client, err := s.factory.Initialize(ctx, endpoint, req.Username, req.Password)
	if err != nil {
		return nil, fmt.Errorf("连接设备失败: %w", err)
	}

	info, err := client.GetDeviceInformation(ctx)
	if err != nil {
		return nil, fmt.Errorf("获取设备信息失败: %w", err)
	}

	now := time.Now().Format("2006-01-02 15:04:05")
	name := req.Name
	if name == "" {
		name = info.Manufacturer + " " + info.Model
	}
	// 厂商以页面手填为准（平台接入标准字典）；未填才回退设备上报值。
	manufacturer := strings.TrimSpace(req.Vendor)
	if manufacturer == "" {
		manufacturer = info.Manufacturer
	}

	device := &domainonvif.Device{
		Name:           name,
		DeviceType:     strings.TrimSpace(req.DeviceType),
		IP:             host,
		Port:           port,
		Username:       req.Username,
		Password:       req.Password,
		Manufacturer:   manufacturer,
		Model:          info.Model,
		Firmware:       info.FirmwareVersion,
		SerialNumber:   info.SerialNumber,
		HardwareID:     info.HardwareID,
		DeviceURI:      endpoint,
		MediaURI:       endpoint,
		PTZURI:         endpoint,
		OnLine:         true,
		EventSubscribe: false,
		DiscoveryMode:  0,
		MediaServerID:  "auto",
		ServerID:       s.serverID,
		CreateTime:     now,
		UpdateTime:     now,
	}

	if err := s.devices.Create(ctx, device); err != nil {
		return nil, err
	}

	if _, err := s.SyncChannels(ctx, device.ID); err != nil {
		return device, fmt.Errorf("设备已添加，但同步通道失败: %w", err)
	}
	return device, nil
}

func (s *Service) ListDevices(ctx context.Context, page, count int, keyword string) ([]*domainonvif.Device, int64, error) {
	return s.devices.List(ctx, page, count, keyword)
}

func (s *Service) DeleteDevice(ctx context.Context, id int64) error {
	if err := s.channels.DeleteByDeviceID(ctx, id); err != nil {
		return err
	}
	return s.devices.Delete(ctx, id)
}

type UpdateDeviceRequest struct {
	Name     string `json:"name"`
	Vendor   string `json:"vendor"`
	Username string `json:"username"`
	Password string `json:"password"`
	Port     int    `json:"port"`
	GbCode   string `json:"gbCode"`
}

func (s *Service) UpdateDevice(ctx context.Context, id int64, req UpdateDeviceRequest) (*domainonvif.Device, error) {
	device, err := s.devices.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		return nil, fmt.Errorf("设备名称不能为空")
	}
	device.Name = name
	if req.Vendor != "" {
		device.Manufacturer = req.Vendor
	}
	if req.Username != "" {
		device.Username = req.Username
	}
	if req.Password != "" {
		device.Password = req.Password
	}
	if req.Port > 0 {
		device.Port = req.Port
	}
	// 允许清空国标编号（显式传空串）
	device.GbCode = strings.TrimSpace(req.GbCode)
	device.UpdateTime = time.Now().Format("2006-01-02 15:04:05")
	if err := s.devices.Update(ctx, device); err != nil {
		return nil, err
	}
	return device, nil
}

func (s *Service) SyncChannels(ctx context.Context, deviceID int64) ([]*domainonvif.Channel, error) {
	device, err := s.devices.GetByID(ctx, deviceID)
	if err != nil {
		return nil, err
	}

	client, err := s.factory.Initialize(ctx, device.DeviceURI, device.Username, device.Password)
	if err != nil {
		s.devices.UpdateOnlineStatus(ctx, deviceID, false)
		return nil, err
	}

	profiles, err := client.GetProfiles(ctx)
	if err != nil {
		s.devices.UpdateOnlineStatus(ctx, deviceID, false)
		return nil, err
	}

	// ONVIF Media Profile ≠ 国标通道：同一 VideoSource 常有主/子码流多个 Profile。
	// 一源一通道；同组全部 Profile 写入 StreamProfiles，供列表选择主/子码流后播放。
	order, groups := groupProfilesByVideoSource(profiles)

	now := time.Now().Format("2006-01-02 15:04:05")
	deviceName := strings.TrimSpace(device.Name)
	if device.CustomName != "" {
		deviceName = strings.TrimSpace(device.CustomName)
	}
	channels := make([]*domainonvif.Channel, 0, len(order))
	for i, key := range order {
		group := groups[key]
		if len(group) == 0 {
			continue
		}
		streamProfiles := make([]domainonvif.StreamProfile, 0, len(group))
		var preferred *onviflib.Profile
		var preferredSP domainonvif.StreamProfile
		bestScore := -1 << 30
		for _, p := range group {
			if p == nil {
				continue
			}
			sp := buildStreamProfile(ctx, client, p)
			streamProfiles = append(streamProfiles, sp)
			score := profilePreferenceScore(p)
			if preferred == nil || score > bestScore {
				preferred = p
				preferredSP = sp
				bestScore = score
			}
		}
		if preferred == nil {
			continue
		}
		ch := channelFromProfile(deviceID, preferred, preferredSP, now)
		ch.StreamProfiles = streamProfiles
		ch.Name = channelName(deviceName, i+1)
		channels = append(channels, ch)
	}

	// 同步时按 VideoSource 保留内码/国标码/用户改名，避免 Open API 与用户编辑失效
	if existing, err := s.channels.ListByDeviceID(ctx, deviceID); err == nil {
		keepCode := make(map[string]string, len(existing))
		keepGb := make(map[string]string, len(existing))
		keepName := make(map[string]string, len(existing))
		for _, row := range existing {
			key := strings.TrimSpace(row.VideoSource)
			if key == "" {
				key = strings.TrimSpace(row.ProfileToken)
			}
			if key == "" {
				continue
			}
			if c := strings.TrimSpace(row.InternalCode); c != "" {
				keepCode[key] = c
			}
			if g := strings.TrimSpace(row.GbCode); g != "" {
				keepGb[key] = g
			}
			if n := strings.TrimSpace(row.Name); n != "" {
				keepName[key] = n
			}
		}
		for _, ch := range channels {
			key := strings.TrimSpace(ch.VideoSource)
			if key == "" {
				key = strings.TrimSpace(ch.ProfileToken)
			}
			if c, ok := keepCode[key]; ok {
				ch.InternalCode = c
			}
			if g, ok := keepGb[key]; ok {
				ch.GbCode = g
			}
			if n, ok := keepName[key]; ok {
				ch.Name = n
			}
		}
	}

	if err := s.channels.DeleteByDeviceID(ctx, deviceID); err != nil {
		return nil, err
	}
	if err := s.channels.BatchCreate(ctx, channels); err != nil {
		return nil, err
	}

	device.OnLine = true
	device.UpdateTime = now
	_ = s.devices.Update(ctx, device)

	streamOptions := 0
	for _, ch := range channels {
		n := len(ch.StreamProfiles)
		if n == 0 {
			n = 1
		}
		streamOptions += n
	}
	fmt.Printf("[onvif] sync device=%d rawProfiles=%d channels=%d streamOptions=%d\n",
		deviceID, len(profiles), len(channels), streamOptions)

	return channels, nil
}

// ChannelCount 设备下逻辑通道数（已按 VideoSource 去重后的条数）
func (s *Service) ChannelCount(ctx context.Context, deviceID int64) (int, error) {
	list, err := s.channels.ListByDeviceID(ctx, deviceID)
	if err != nil {
		return 0, err
	}
	return len(list), nil
}

func (s *Service) ListChannels(ctx context.Context, page, count int, deviceID int64) ([]*domainonvif.Channel, int64, error) {
	list, total, err := s.channels.List(ctx, page, count, deviceID)
	for _, ch := range list {
		enrichChannelDisplay(ch)
	}
	return list, total, err
}

type UpdateChannelRequest struct {
	ChannelID    int64  `json:"channelId"`
	HasAudio     *bool  `json:"hasAudio"`
	ProfileToken string `json:"profileToken"`
}

// UpdateChannel 更新通道偏好：开启音频、默认码流（Profile）
func (s *Service) UpdateChannel(ctx context.Context, req UpdateChannelRequest) error {
	ch, err := s.channels.GetByID(ctx, req.ChannelID)
	if err != nil {
		return err
	}
	if req.HasAudio != nil {
		ch.HasAudio = *req.HasAudio
	}
	token := strings.TrimSpace(req.ProfileToken)
	if token != "" {
		preferAudio := ch.HasAudio
		if err := applyStreamProfile(ch, token); err != nil {
			return err
		}
		// 码流切换不覆盖用户「开启音频」偏好
		ch.HasAudio = preferAudio
	}
	if ch.ProfilesJSON == "" && len(ch.StreamProfiles) > 0 {
		if b, err := json.Marshal(ch.StreamProfiles); err == nil {
			ch.ProfilesJSON = string(b)
		}
	}
	return s.channels.Update(ctx, ch)
}

func (s *Service) ProbeAll(ctx context.Context) error {
	devices, _, err := s.devices.List(ctx, 1, 1000, "")
	if err != nil {
		return err
	}
	for _, d := range devices {
		client, err := s.factory.NewClient(d.DeviceURI, d.Username, d.Password)
		if err != nil {
			_ = s.devices.UpdateOnlineStatus(ctx, d.ID, false)
			continue
		}
		if err := client.Initialize(ctx); err != nil {
			_ = s.devices.UpdateOnlineStatus(ctx, d.ID, false)
			continue
		}
		if _, err := client.GetDeviceInformation(ctx); err != nil {
			_ = s.devices.UpdateOnlineStatus(ctx, d.ID, false)
			continue
		}
		_ = s.devices.UpdateOnlineStatus(ctx, d.ID, true)
		// 探活成功即记一次心跳，供「统计-心跳」列展示。键与前端一致：用设备 rawId。
		if s.keepalive != nil {
			_ = s.keepalive.PushKeepalive(ctx, strconv.FormatInt(d.ID, 10), time.Now().UnixMilli())
		}
	}
	return nil
}

// SetKeepalivePusher 注入保活时间戳写入器（main 装配时调用）。
func (s *Service) SetKeepalivePusher(p KeepalivePusher) {
	s.keepalive = p
}

// StartHeartbeat 周期探活：ONVIF 在线状态只在探活时刷新，不定时会话会把
// "设备已下线但平台仍显示在线"长期固化。这里按固定周期跑 ProbeAll。
func (s *Service) StartHeartbeat(ctx context.Context, interval time.Duration) {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := s.ProbeAll(ctx); err != nil {
					applog.Warnf("[onvif] 周期探活失败: %v", err)
				}
			}
		}
	}()
}

// SetEventSubscribe 开启/关闭某设备的事件订阅（PullPoint），立即生效。
// 关闭时同步撤销该设备当前订阅；开启时由下一轮对齐补建（也可立即触发）。
func (s *Service) SetEventSubscribe(ctx context.Context, id int64, enable bool) error {
	dev, err := s.devices.GetByID(ctx, id)
	if err != nil || dev == nil {
		return fmt.Errorf("设备不存在")
	}
	dev.EventSubscribe = enable
	dev.UpdateTime = time.Now().Format("2006-01-02 15:04:05")
	if err := s.devices.Update(ctx, dev); err != nil {
		return err
	}
	if !enable {
		// 立即撤销该设备订阅，不必等下一轮对齐。
		s.evMu.Lock()
		if cancel, ok := s.evSubs[id]; ok {
			cancel()
			delete(s.evSubs, id)
		}
		s.evMu.Unlock()
	} else {
		// 立即补建（异步，设备不可达时由拉取循环自行退避重试）。
		go s.reconcileEventSubs(context.Background())
	}
	return nil
}

// GetEventSubscribe 查询某设备是否启用事件订阅。
func (s *Service) GetEventSubscribe(ctx context.Context, id int64) (bool, error) {
	dev, err := s.devices.GetByID(ctx, id)
	if err != nil || dev == nil {
		return false, fmt.Errorf("设备不存在")
	}
	return dev.EventSubscribe, nil
}

type PlayResult struct {
	App             string            `json:"app"`
	Stream          string            `json:"stream"`
	MediaServerID   string            `json:"mediaServerId"`
	ConfigCodec     string            `json:"configCodec"`
	VideoCodec      string            `json:"videoCodec"`
	AudioCodec      string            `json:"audioCodec"`
	HasAudio        bool              `json:"hasAudio"`
	PreferredPlayer string            `json:"preferredPlayer"`
	StreamChannel   string            `json:"streamChannel"`
	StreamType      string            `json:"streamType"`
	MediaResolution string            `json:"mediaResolution"`
	URLs            map[string]string `json:"urls"`
}

func (s *Service) StartPlay(ctx context.Context, channelID int64, profileToken string) (result *PlayResult, err error) {
	playStart := time.Now()
	ch, err := s.channels.GetByID(ctx, channelID)
	if err != nil {
		return nil, err
	}
	device, err := s.devices.GetByID(ctx, ch.DeviceID)
	if err != nil {
		return nil, err
	}
	if err := applyStreamProfile(ch, profileToken); err != nil {
		return nil, err
	}
	enrichChannelDisplay(ch)

	app := mediaurl.LiveApp
	vhost := "__defaultVhost__"
	stream := mediaurl.LiveStream(device.InternalCode, ch.InternalCode)
	if stream == "" {
		return nil, fmt.Errorf("设备或通道内码缺失")
	}

	// 起流合并 + 状态机：同一路流串行起流，并发点播不反复 AddStreamProxy 互踢。
	if s.lifecycle != nil {
		unlock := s.lifecycle.Lock(app, stream)
		defer unlock()
		s.lifecycle.BeginStart(app, stream)
		defer func() {
			if err != nil {
				s.lifecycle.BeginStop(app, stream)
			}
		}()
	}

	prefer := device.MediaServerID
	if prefer == "" {
		prefer = "auto"
	}
	node, err := s.media.ResolveForStream(ctx, app, stream, prefer)
	if err != nil {
		return nil, err
	}

	if info := node.LookupStream(ctx, app, stream); isStreamReadyForPlay(info, ch.StreamChannel) {
		applog.Infof("[onvif] 复用就绪流 stream=%s bytes=%d fps=%d 耗时=%s", stream, info.BytesSpeed, info.VideoFps, time.Since(playStart))
		if s.lifecycle != nil {
			s.lifecycle.MarkLive(app, stream)
		}
		return s.buildPlayResult(app, stream, ch, info, node), nil
	}
	resetStart := time.Now()
	s.resetONVIFStream(ctx, vhost, app, stream, node)
	applog.Infof("[onvif] 复位旧流 stream=%s 耗时=%s", stream, time.Since(resetStart))
	time.Sleep(150 * time.Millisecond)

	rtspStart := time.Now()
	rtspURL, err := s.resolveRTSPURL(ctx, device, ch, ch.StreamURI == "")
	if err != nil {
		applog.Warnf("[onvif] 解析RTSP失败 stream=%s err=%v 耗时=%s", stream, err, time.Since(rtspStart))
		return nil, err
	}
	applog.Infof("[onvif] RTSP来源就绪 stream=%s 耗时=%s", stream, time.Since(rtspStart))

	// rtp_type=1: RTSP over TCP（海康等仅支持 TCP 时必需）；auto_close=false 避免切换播放器时被 ZMS 拆掉代理
	proxyStart := time.Now()
	resp, err := node.AddStreamProxy(ctx, vhost, app, stream, rtspURL, "1", true, false, false)
	if err != nil {
		applog.Warnf("[onvif] 拉流代理失败 stream=%s err=%v 耗时=%s", stream, err, time.Since(proxyStart))
		return nil, fmt.Errorf("媒体节点拉流代理失败: %w", err)
	}
	if resp != nil && resp.Code != 0 {
		applog.Warnf("[onvif] 拉流代理返回错误 stream=%s msg=%s 耗时=%s", stream, resp.Msg, time.Since(proxyStart))
		return nil, fmt.Errorf("媒体节点拉流代理失败: %s", resp.Msg)
	}
	if resp != nil && resp.Key != "" {
		s.proxyKeys.Store(stream, resp.Key)
	}
	s.media.BindStream(node.ID(), app, stream)
	applog.Infof("[onvif] 拉流代理已建 stream=%s node=%s 耗时=%s", stream, node.ID(), time.Since(proxyStart))

	// 地址先行：拉流代理已建（流对象已存在，播放器可连），立即返回可播地址；
	// 不再在请求里同步死等首帧（15s）或超时报错——那会把相机 RTSP 的偶发抖动放大成“十几秒/红条”。
	// 只给一个很短的宽限(~1.2s)尽量拿到编码信息，拿不到就用通道配置的 codec 兜底，交给播放器/ZMS 继续等帧。
	waitStart := time.Now()
	mediaInfo := s.waitStreamReady(ctx, app, stream, ch.StreamChannel, node)
	if mediaInfo != nil {
		applog.Infof("[onvif] 就绪 stream=%s bytes=%d fps=%d 等待=%s 总耗时=%s", stream, mediaInfo.BytesSpeed, mediaInfo.VideoFps, time.Since(waitStart), time.Since(playStart))
		if s.lifecycle != nil {
			s.lifecycle.MarkLive(app, stream)
		}
	} else {
		applog.Infof("[onvif] 地址先行返回(首帧稍后就绪) stream=%s 等待=%s 总耗时=%s", stream, time.Since(waitStart), time.Since(playStart))
	}

	return s.buildPlayResult(app, stream, ch, mediaInfo, node), nil
}

func (s *Service) resetONVIFStream(ctx context.Context, vhost, app, stream string, node port.MediaEndpoint) {
	if v, ok := s.proxyKeys.Load(stream); ok {
		if key, ok := v.(string); ok && key != "" {
			_ = node.DelStreamProxy(ctx, key)
		}
		s.proxyKeys.Delete(stream)
	}
	_ = node.DelStreamProxy(ctx, fmt.Sprintf("%s/%s/%s", vhost, app, stream))
	_ = node.CloseStreams(ctx, vhost, app, stream)
}

// PullURL 返回该通道相机的原生 RTSP 地址（含鉴权注入），供 zstorage 直连拉流录制，不经 ZMS。
// 只读取流配置，不建 ZMS 代理、不启动任何推流。
func (s *Service) PullURL(ctx context.Context, channelID int64) (string, error) {
	ch, err := s.channels.GetByID(ctx, channelID)
	if err != nil {
		return "", err
	}
	device, err := s.devices.GetByID(ctx, ch.DeviceID)
	if err != nil {
		return "", err
	}
	enrichChannelDisplay(ch)
	return s.resolveRTSPURL(ctx, device, ch, ch.StreamURI == "")
}

func (s *Service) resolveRTSPURL(ctx context.Context, device *domainonvif.Device, ch *domainonvif.Channel, forceRefresh bool) (string, error) {
	rtspURL := ch.StreamURI
	if forceRefresh || rtspURL == "" {
		client, err := s.factory.Initialize(ctx, device.DeviceURI, device.Username, device.Password)
		if err != nil {
			return "", err
		}
		streamURI, err := client.GetStreamURI(ctx, ch.ProfileToken)
		if err != nil {
			return "", err
		}
		rtspURL = streamURI.URI
	}
	if device.Username != "" && !strings.Contains(rtspURL, "@") {
		rtspURL = injectRTSPAuth(rtspURL, device.Username, device.Password)
	}
	return rtspURL, nil
}

func (s *Service) waitStreamReady(ctx context.Context, app, stream, streamChannel string, node port.MediaEndpoint) *port.StreamProbe {
	// 地址先行模式下只做很短的宽限：能立刻拿到首帧/编码信息最好，拿不到就返回(交播放器等帧)，绝不长时间阻塞请求。
	deadline := time.Now().Add(1200 * time.Millisecond)
	for {
		if info := node.LookupStream(ctx, app, stream); isStreamReadyForPlay(info, streamChannel) {
			return info
		}
		if time.Now().After(deadline) {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(150 * time.Millisecond):
		}
	}
}

func (s *Service) buildPlayResult(app, stream string, ch *domainonvif.Channel, info *port.StreamProbe, node port.MediaEndpoint) *PlayResult {
	configCodec := ch.ConfigCodec
	if configCodec == "" {
		configCodec = normalizeVideoCodec(ch.Codec)
	}
	mediaCodec := ""
	mediaAudio := ""
	hasAudio := false
	mediaRes := ""
	if info != nil {
		mediaCodec = normalizeVideoCodec(info.VideoCodec)
		mediaAudio = normalizeAudioCodec(info.AudioCodec)
		hasAudio = info.Audio
		if info.Width > 0 && info.Height > 0 {
			mediaRes = fmt.Sprintf("%dx%d", info.Width, info.Height)
		}
	}
	videoCodec := mediaCodec
	if videoCodec == "" {
		videoCodec = configCodec
	}
	return &PlayResult{
		App:             app,
		Stream:          stream,
		MediaServerID:   node.ID(),
		ConfigCodec:     configCodec,
		VideoCodec:      videoCodec,
		AudioCodec:      mediaAudio,
		HasAudio:        hasAudio,
		PreferredPlayer: resolvePreferredPlayer(videoCodec, mediaAudio, hasAudio),
		StreamChannel:   ch.StreamChannel,
		StreamType:      ch.StreamType,
		MediaResolution: mediaRes,
		URLs:            node.PlayURLs(app, stream),
	}
}

func normalizeVideoCodec(raw string) string {
	raw = strings.ToUpper(strings.TrimSpace(raw))
	switch {
	case raw == "", raw == "-":
		return ""
	case strings.Contains(raw, "265"), raw == "HEVC":
		return "H265"
	case strings.Contains(raw, "264"), raw == "AVC":
		return "H264"
	default:
		return raw
	}
}

func (s *Service) StopPlay(ctx context.Context, channelID int64, profileToken string) error {
	ch, err := s.channels.GetByID(ctx, channelID)
	if err != nil {
		return err
	}
	_ = applyStreamProfile(ch, profileToken)
	app := mediaurl.LiveApp
	vhost := "__defaultVhost__"
	stream := ""
	if dev, derr := s.devices.GetByID(ctx, ch.DeviceID); derr == nil && dev != nil {
		stream = mediaurl.LiveStream(dev.InternalCode, ch.InternalCode)
	}
	if stream == "" {
		return fmt.Errorf("设备或通道内码缺失")
	}
	if s.lifecycle != nil {
		s.lifecycle.BeginStop(app, stream)
	}
	if node, err := s.media.ResolveForStream(ctx, app, stream, "auto"); err == nil {
		s.resetONVIFStream(ctx, vhost, app, stream, node)
	}
	s.media.UnbindStream(app, stream)
	return nil
}

type PTZRequest struct {
	ChannelID int64   `json:"channelId"`
	Command   string  `json:"command"`
	Speed     float64 `json:"speed"`
}

func (s *Service) PTZControl(ctx context.Context, req PTZRequest) error {
	ch, err := s.channels.GetByID(ctx, req.ChannelID)
	if err != nil {
		return err
	}
	if !ch.HasPTZ {
		return fmt.Errorf("该通道不支持PTZ")
	}

	device, err := s.devices.GetByID(ctx, ch.DeviceID)
	if err != nil {
		return err
	}

	client, err := s.factory.Initialize(ctx, device.DeviceURI, device.Username, device.Password)
	if err != nil {
		return err
	}

	speed := req.Speed
	if speed <= 0 {
		speed = 0.5
	}

	// 方向映射与国标/插件的归一化取值保持一致：8 方向 + 变倍 + 停。
	// 斜向不是两条命令的拼接，而是同一次 ContinuousMove 里 pan/tilt 同时非零——
	// 拆成两次连续移动会让云台先水平后垂直地"拐弯"，而不是斜着走。
	var velocity *onviflib.PTZSpeed
	switch strings.ToUpper(req.Command) {
	case "LEFT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: -speed, Y: 0}}
	case "RIGHT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: speed, Y: 0}}
	case "UP":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: 0, Y: speed}}
	case "DOWN":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: 0, Y: -speed}}
	case "UPLEFT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: -speed, Y: speed}}
	case "UPRIGHT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: speed, Y: speed}}
	case "DOWNLEFT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: -speed, Y: -speed}}
	case "DOWNRIGHT":
		velocity = &onviflib.PTZSpeed{PanTilt: &onviflib.Vector2D{X: speed, Y: -speed}}
	case "ZOOMIN":
		velocity = &onviflib.PTZSpeed{Zoom: &onviflib.Vector1D{X: speed}}
	case "ZOOMOUT":
		velocity = &onviflib.PTZSpeed{Zoom: &onviflib.Vector1D{X: -speed}}
	case "STOP":
		return client.Stop(ctx, ch.ProfileToken, true, true)
	default:
		return fmt.Errorf("不支持的PTZ命令: %s", req.Command)
	}

	timeout := "PT1S"
	return client.ContinuousMove(ctx, ch.ProfileToken, velocity, &timeout)
}

// QueryPresets returns presets reported by the ONVIF camera.
func (s *Service) QueryPresets(ctx context.Context, channelID int64) ([]domainptz.Preset, error) {
	ch, _, client, err := s.ptzClient(ctx, channelID)
	if err != nil {
		return nil, err
	}
	list, err := client.GetPresets(ctx, ch.ProfileToken)
	if err != nil {
		return nil, err
	}
	out := make([]domainptz.Preset, 0, len(list))
	for _, p := range list {
		if p == nil {
			continue
		}
		out = append(out, domainptz.Preset{
			PresetID:   p.Token,
			PresetName: p.Name,
		})
	}
	return out, nil
}

func (s *Service) GotoPreset(ctx context.Context, channelID int64, presetToken string) error {
	ch, _, client, err := s.ptzClient(ctx, channelID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(presetToken) == "" {
		return fmt.Errorf("预置位编号不能为空")
	}
	return client.GotoPreset(ctx, ch.ProfileToken, presetToken, nil)
}

func (s *Service) SetPreset(ctx context.Context, channelID int64, presetToken, presetName string) (string, error) {
	ch, _, client, err := s.ptzClient(ctx, channelID)
	if err != nil {
		return "", err
	}
	token, err := client.SetPreset(ctx, ch.ProfileToken, presetName, presetToken)
	if err != nil {
		return "", err
	}
	return token, nil
}

func (s *Service) RemovePreset(ctx context.Context, channelID int64, presetToken string) error {
	ch, _, client, err := s.ptzClient(ctx, channelID)
	if err != nil {
		return err
	}
	if strings.TrimSpace(presetToken) == "" {
		return fmt.Errorf("预置位编号不能为空")
	}
	return client.RemovePreset(ctx, ch.ProfileToken, presetToken)
}

func (s *Service) ptzClient(ctx context.Context, channelID int64) (*domainonvif.Channel, *domainonvif.Device, *onviflib.Client, error) {
	ch, err := s.channels.GetByID(ctx, channelID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !ch.HasPTZ {
		return nil, nil, nil, fmt.Errorf("该通道不支持PTZ")
	}
	device, err := s.devices.GetByID(ctx, ch.DeviceID)
	if err != nil {
		return nil, nil, nil, err
	}
	client, err := s.factory.Initialize(ctx, device.DeviceURI, device.Username, device.Password)
	if err != nil {
		return nil, nil, nil, err
	}
	return ch, device, client, nil
}

func injectRTSPAuth(rawURL, username, password string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	u.User = url.UserPassword(username, password)
	return u.String()
}

// channelName 统一通道展示名：设备名_channel_N
func channelName(deviceName string, index int) string {
	return shared.DefaultChannelName(deviceName, index)
}

// groupProfilesByVideoSource 按视频源归组，组内保留全部主/子码流 Profile。
func groupProfilesByVideoSource(profiles []*onviflib.Profile) ([]string, map[string][]*onviflib.Profile) {
	groups := make(map[string][]*onviflib.Profile, len(profiles))
	order := make([]string, 0, len(profiles))
	for _, p := range profiles {
		if p == nil {
			continue
		}
		key := videoSourceKey(p)
		if _, ok := groups[key]; !ok {
			order = append(order, key)
		}
		groups[key] = append(groups[key], p)
	}
	return order, groups
}

func buildStreamProfile(ctx context.Context, client *onviflib.Client, p *onviflib.Profile) domainonvif.StreamProfile {
	sp := domainonvif.StreamProfile{
		ProfileToken: p.Token,
		HasAudio:     p.AudioSourceConfiguration != nil,
		HasPTZ:       p.PTZConfiguration != nil,
	}
	if p.VideoEncoderConfiguration != nil {
		if res := p.VideoEncoderConfiguration.Resolution; res != nil && res.Width > 0 && res.Height > 0 {
			sp.Resolution = fmt.Sprintf("%dx%d", res.Width, res.Height)
		}
		if p.VideoEncoderConfiguration.Encoding != "" {
			sp.Codec = p.VideoEncoderConfiguration.Encoding
		}
	}
	if streamURI, err := client.GetStreamURI(ctx, p.Token); err == nil && streamURI != nil {
		sp.StreamURI = streamURI.URI
	}
	sp.StreamChannel = parseRTSPStreamChannel(sp.StreamURI)
	sp.StreamType = streamTypeLabel(sp.StreamChannel)
	sp.Label = streamProfileLabel(p, sp)
	return sp
}

func streamProfileLabel(p *onviflib.Profile, sp domainonvif.StreamProfile) string {
	if sp.StreamType != "" {
		return sp.StreamType
	}
	name := strings.ToLower(strings.TrimSpace(p.Name))
	switch {
	case strings.Contains(name, "main") || strings.Contains(name, "主"):
		return "主码流"
	case strings.Contains(name, "sub") || strings.Contains(name, "子"):
		return "子码流"
	}
	if label := strings.TrimSpace(p.Name); label != "" {
		return label
	}
	return p.Token
}

func channelFromProfile(deviceID int64, p *onviflib.Profile, sp domainonvif.StreamProfile, now string) *domainonvif.Channel {
	ch := &domainonvif.Channel{
		DeviceID:      deviceID,
		ProfileToken:  sp.ProfileToken,
		Resolution:    sp.Resolution,
		Codec:         sp.Codec,
		StreamURI:     sp.StreamURI,
		StreamChannel: sp.StreamChannel,
		StreamType:    sp.StreamType,
		HasAudio:      sp.HasAudio,
		HasPTZ:        sp.HasPTZ,
		Status:        "ON",
		CreateTime:    now,
		UpdateTime:    now,
	}
	if p.VideoEncoderConfiguration != nil {
		ch.EncoderToken = p.VideoEncoderConfiguration.Token
	}
	if p.VideoSourceConfiguration != nil {
		ch.VideoSource = p.VideoSourceConfiguration.SourceToken
	}
	enrichChannelMeta(ch, p.Name)
	return ch
}

// applyStreamProfile 按所选 Profile 覆盖通道当前码流字段（不写库，仅用于本次播放）。
func applyStreamProfile(ch *domainonvif.Channel, profileToken string) error {
	token := strings.TrimSpace(profileToken)
	if token == "" || token == ch.ProfileToken {
		return nil
	}
	for _, sp := range ch.StreamProfiles {
		if sp.ProfileToken != token {
			continue
		}
		ch.ProfileToken = sp.ProfileToken
		ch.Resolution = sp.Resolution
		ch.Codec = sp.Codec
		ch.StreamURI = sp.StreamURI
		ch.StreamChannel = sp.StreamChannel
		ch.StreamType = sp.StreamType
		if sp.Label != "" {
			ch.StreamType = firstNonEmpty(sp.StreamType, sp.Label)
		}
		ch.ConfigCodec = normalizeVideoCodec(sp.Codec)
		return nil
	}
	return fmt.Errorf("通道不存在码流 Profile: %s", token)
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func videoSourceKey(p *onviflib.Profile) string {
	if p.VideoSourceConfiguration != nil {
		tok := strings.TrimSpace(p.VideoSourceConfiguration.SourceToken)
		if tok != "" {
			return "vs:" + tok
		}
		cfg := strings.TrimSpace(p.VideoSourceConfiguration.Token)
		if cfg != "" {
			return "vsc:" + cfg
		}
	}
	// 无 VideoSource 时无法归并，按 Profile 各自成通道
	return "profile:" + p.Token
}

func profilePreferenceScore(p *onviflib.Profile) int {
	score := 0
	name := strings.ToLower(strings.TrimSpace(p.Name))
	switch {
	case strings.Contains(name, "main") || strings.Contains(name, "主"):
		score += 1000
	case strings.Contains(name, "sub") || strings.Contains(name, "子"):
		score -= 500
	}
	// Profile_1 / MediaProfile_000 等常见主码流命名略优先
	if strings.HasSuffix(name, "_1") || strings.HasSuffix(name, "001") || strings.Contains(name, "profile_1") {
		score += 100
	}
	if p.VideoEncoderConfiguration != nil && p.VideoEncoderConfiguration.Resolution != nil {
		r := p.VideoEncoderConfiguration.Resolution
		if r.Width > 0 && r.Height > 0 {
			score += r.Width * r.Height / 10000
		}
	}
	return score
}

func sanitizeStream(token string) string {
	token = strings.ReplaceAll(token, " ", "_")
	token = strings.ReplaceAll(token, "/", "_")
	if len(token) > 32 {
		return token[:32]
	}
	return token
}
