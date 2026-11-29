package recordplan

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	assetapp "zero-web-server/internal/application/asset"
	onvifapp "zero-web-server/internal/application/onvif"
	playapp "zero-web-server/internal/application/play"
	publishauth "zero-web-server/internal/application/publishauth"
	storagenodeapp "zero-web-server/internal/application/storagenode"
	domainasset "zero-web-server/internal/domain/asset"
	domainrecordplan "zero-web-server/internal/domain/recordplan"
	"zero-web-server/internal/domain/shared"
	"zero-web-server/internal/mediaurl"
	"zero-web-server/internal/storagekit"
	applog "zero-web-server/pkg/log"
)

type PlanView struct {
	domainrecordplan.Plan
	PlanItemList []domainrecordplan.Item `json:"planItemList"`
	ChannelCount int64                   `json:"channelCount"`
}

type LinkParam struct {
	PlanID      int   `json:"planId"`
	ChannelIds  []int `json:"channelIds"`
	DeviceDbIds []int `json:"deviceDbIds"`
	AllLink     *bool `json:"allLink"`
}

type Service struct {
	repo        domainrecordplan.Repository
	play        *playapp.Service
	publish     *publishauth.PublishRegistry
	storageNode *storagenodeapp.Service
	onvif       *onvifapp.Service
	asset       *assetapp.Service
	assetRepo   domainasset.Repository
	serverID    string
	active      sync.Map // channelID -> streamKey "app/stream"
	meta        sync.Map // channelID -> activeMeta
	stopCh      chan struct{}
}

type activeMeta struct {
	DeviceID   string
	ChannelID  string
	App        string
	Stream     string
	Sidecar    bool   // 旁路录制（zstorage）
	ChannelKey string // 旁路：zstorage 的 channel_key（内码_内码）
	StorageID  string // 旁路：存储节点 node_id
	StartedZMS bool   // 旁路：是否已让 ZMS 出流（GB/插件才需要，停时要停源）
	StartKind  string // 旁路起流方式："gb" / "plugin" / ""(onvif 直连，无需停源)
	ResourceID string // 旁路 plugin：统一资源 id，用于 StopLive
}

func NewService(repo domainrecordplan.Repository, play *playapp.Service, publish *publishauth.PublishRegistry, storageNode *storagenodeapp.Service, onvif *onvifapp.Service, asset *assetapp.Service, assetRepo domainasset.Repository, serverID string) *Service {
	return &Service{
		repo: repo, play: play, publish: publish, storageNode: storageNode, onvif: onvif,
		asset: asset, assetRepo: assetRepo, serverID: serverID,
		stopCh: make(chan struct{}),
	}
}

func (s *Service) Start() {
	go s.loop()
}

func (s *Service) Stop() { close(s.stopCh) }

func (s *Service) loop() {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	// 旁路 plugin 续流看护：SDK 推流非常驻，断了就重建，保证 zstorage 有源可拉。
	ensureTicker := time.NewTicker(15 * time.Second)
	defer ensureTicker.Stop()
	s.tick()
	for {
		select {
		case <-ticker.C:
			s.tick()
		case <-ensureTicker.C:
			s.ensureActivePluginSources()
		case <-s.stopCh:
			return
		}
	}
}

func (s *Service) tick() {
	now := time.Now()
	weekDay := int(now.Weekday())
	if weekDay == 0 {
		weekDay = 7
	}
	index := now.Hour()*60 + now.Minute()
	channels, err := s.repo.QueryRecordingChannels(weekDay, index)
	if err != nil {
		applog.Warnf("[record-plan] query recording channels: %v", err)
		return
	}
	need := make(map[int]domainrecordplan.ChannelRecord, len(channels))
	for _, ch := range channels {
		need[ch.ID] = ch
	}
	// 窗口外：主动停流
	s.active.Range(func(k, v any) bool {
		chID := k.(int)
		if _, ok := need[chID]; ok {
			return true
		}
		s.stopRecord(chID)
		return true
	})
	for _, ch := range need {
		if _, ok := s.active.Load(ch.ID); ok {
			continue
		}
		if !s.canRecord(ch) {
			continue
		}
		go s.startRecord(ch)
	}
}

// canRecord 判定该通道在当前计划下是否应起录。
// 旁路(有存储节点)：ONVIF 直连相机 RTSP、插件/SDK 经 ZMS 出流，都只需统一通道 ID；
// GB28181 需设备/GB 编号齐全。本地 MP4：沿用原 GB28181 条件，不改变既有行为。
func (s *Service) canRecord(ch domainrecordplan.ChannelRecord) bool {
	if ch.StorageNodeID != "" {
		switch ch.Protocol {
		case "onvif", "plugin":
			return ch.ID > 0
		}
	}
	return ch.DataType == shared.ChannelDataTypeGB28181 && ch.DeviceID != "" && ch.GBDeviceID != ""
}

func (s *Service) startRecord(ch domainrecordplan.ChannelRecord) {
	app := mediaurl.LiveApp
	stream := mediaurl.LiveStream(ch.DeviceInternalCode, ch.InternalCode)
	if stream == "" {
		applog.Warnf("[record-plan] skip channel=%d: device/channel internal code missing", ch.ID)
		return
	}
	// 旁路录制（zstorage）：通道绑定 storage_node_id 时走 PS 槽位录制，不再启用 MP4。
	if ch.StorageNodeID != "" && s.storageNode != nil {
		s.startSidecarRecording(ch, app, stream)
		return
	}
	s.publish.EnableMP4(app, stream)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	content, err := s.play.StartPlay(ctx, ch.DeviceID, ch.GBDeviceID)
	if err != nil {
		s.publish.DisableMP4(app, stream)
		applog.Warnf("[record-plan] start play failed channel=%d %s/%s: %v", ch.ID, ch.DeviceID, ch.GBDeviceID, err)
		return
	}
	keyApp, keyStream := app, stream
	if content != nil && content.App != "" && content.Stream != "" {
		keyApp, keyStream = content.App, content.Stream
	}
	s.active.Store(ch.ID, keyApp+"/"+keyStream)
	s.meta.Store(ch.ID, activeMeta{
		DeviceID: ch.DeviceID, ChannelID: ch.GBDeviceID,
		App: keyApp, Stream: keyStream,
	})
	applog.Infof("[record-plan] recording start channel=%d stream=%s/%s", ch.ID, keyApp, keyStream)
}

// startSidecarRecording 在存储节点上按 channel_key 拉流旁路录 PS。
// ONVIF：直接取相机原生 RTSP 直连录制，不经 ZMS。
// 插件/SDK：借 asset 服务触发插件→ZMS 出流，再拉 ZMS 的 RTSP（StartedZMS=true，停时 StopLive）。
// GB28181：先 StartPlay 让 ZMS 出流（StartedZMS=true），拉 ZMS 的 RTSP。
func (s *Service) startSidecarRecording(ch domainrecordplan.ChannelRecord, app, stream string) {
	node, err := s.storageNode.Resolve(ch.StorageNodeID)
	if err != nil {
		applog.Warnf("[record-plan] sidecar channel=%d resolve storage node %q: %v", ch.ID, ch.StorageNodeID, err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var pullURL string
	startKind := ""
	resID := ""
	switch ch.Protocol {
	case "onvif":
		if s.onvif == nil {
			applog.Warnf("[record-plan] sidecar channel=%d: onvif 服务未注入，跳过", ch.ID)
			return
		}
		url, perr := s.onvif.PullURL(ctx, int64(ch.ID))
		if perr != nil || url == "" {
			applog.Warnf("[record-plan] sidecar channel=%d onvif 取流地址失败: %v", ch.ID, perr)
			return
		}
		pullURL = url
		// onvif 直连相机，无需让 ZMS 出流，停时也无需停源。
	case "plugin":
		url, rid, perr := s.startPluginLive(ctx, ch)
		if perr != nil {
			applog.Warnf("[record-plan] sidecar channel=%d plugin 起流失败: %v", ch.ID, perr)
			return
		}
		pullURL, resID, startKind = url, rid, "plugin"
	default: // gb28181
		content, perr := s.play.StartPlay(ctx, ch.DeviceID, ch.GBDeviceID)
		if perr != nil {
			applog.Warnf("[record-plan] sidecar channel=%d start play %s/%s: %v", ch.ID, ch.DeviceID, ch.GBDeviceID, perr)
			return
		}
		startKind = "gb"
		if content != nil {
			pullURL = content.Rtsp
		}
		if pullURL == "" {
			s.stopSidecarSource("gb", "", ch.DeviceID, ch.GBDeviceID)
			applog.Warnf("[record-plan] sidecar channel=%d: ZMS 未返回 RTSP 拉流地址", ch.ID)
			return
		}
	}

	cli := storagekit.NewClient(node.IP, node.HTTPPort, node.Secret)
	resp, rerr := cli.RecordStart(ctx, stream, pullURL)
	if rerr != nil || resp.Code != 0 {
		s.stopSidecarSource(startKind, resID, ch.DeviceID, ch.GBDeviceID)
		msg := ""
		if resp != nil {
			msg = resp.Msg
		}
		applog.Warnf("[record-plan] sidecar channel=%d record/start node=%s err=%v msg=%s", ch.ID, node.NodeID, rerr, msg)
		return
	}
	s.active.Store(ch.ID, app+"/"+stream)
	s.meta.Store(ch.ID, activeMeta{
		DeviceID: ch.DeviceID, ChannelID: ch.GBDeviceID,
		App: app, Stream: stream,
		Sidecar: true, ChannelKey: stream, StorageID: node.NodeID,
		StartedZMS: startKind != "", StartKind: startKind, ResourceID: resID,
	})
	applog.Infof("[record-plan] sidecar recording start channel=%d proto=%s node=%s channel_key=%s", ch.ID, ch.Protocol, node.NodeID, stream)
}

// startPluginLive 借 asset 服务让插件/SDK 通道经 ZMS 出流，返回可拉流的 RTSP 地址与资源 id。
func (s *Service) startPluginLive(ctx context.Context, ch domainrecordplan.ChannelRecord) (url, resID string, err error) {
	if s.asset == nil || s.assetRepo == nil {
		return "", "", fmt.Errorf("asset 服务未注入")
	}
	res, rerr := s.assetRepo.GetResourceByInternalCode(ch.InternalCode)
	if rerr != nil || res == nil {
		return "", "", fmt.Errorf("插件通道资源不存在: %s", ch.InternalCode)
	}
	content, cerr := s.asset.StartLive(ctx, res.ID, "")
	if cerr != nil {
		return "", res.ID, fmt.Errorf("插件起流失败: %w", cerr)
	}
	if content == nil || strings.TrimSpace(content.Rtsp) == "" {
		_ = s.asset.StopLive(ctx, res.ID)
		return "", res.ID, fmt.Errorf("插件未返回 RTSP 地址")
	}
	return content.Rtsp, res.ID, nil
}

// ensureActivePluginSources 看护正在录的 plugin 通道：asset 侧 StartLive 幂等——流健康则直接复用、
// 不重复推；流断了则重建 SDK 推流，让 zstorage 尽快重新拉到。每 15s 一轮。
func (s *Service) ensureActivePluginSources() {
	if s.asset == nil {
		return
	}
	s.meta.Range(func(k, v any) bool {
		m, ok := v.(activeMeta)
		if !ok || !m.Sidecar || m.StartKind != "plugin" || m.ResourceID == "" {
			return true
		}
		chID := k.(int)
		go func(resID string, id int) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if _, err := s.asset.StartLive(ctx, resID, ""); err != nil {
				applog.Warnf("[record-plan] 旁路 plugin 续流失败 channel=%d res=%s: %v", id, resID, err)
			}
		}(m.ResourceID, chID)
		return true
	})
}

// stopSidecarSource 停止侧路录制所依赖的源：gb→StopPlay，plugin→StopLive；onvif 直连无需停。
func (s *Service) stopSidecarSource(kind, resID, deviceID, channelID string) {
	switch kind {
	case "gb":
		if s.play != nil {
			_ = s.play.StopPlay(deviceID, channelID)
		}
	case "plugin":
		if s.asset != nil && strings.TrimSpace(resID) != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			_ = s.asset.StopLive(ctx, resID)
			cancel()
		}
	}
}

// ReconcileStorageNode 在某存储节点（zstorage）重启后，重建该节点上的旁路录制。
//
// 背景：zstorage 的录制任务只存进程内存，重启即清空；而平台侧的 active/meta 仍认为
// 这些通道“在录”，导致 tick 巡检直接跳过，于是重启后不再续录。
// 做法：清掉该节点上陈旧的旁路 active/meta 标记（旧任务已随进程消失，无需也不是不能
// record/stop；也不主动停 ZMS 出流——startSidecarRecording 会复用仍在推的流），随后触发
// 一次巡检，按当前录制计划窗口重新下发 record/start。
func (s *Service) ReconcileStorageNode(nodeID string) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return
	}
	var ids []int
	s.meta.Range(func(k, v any) bool {
		m, ok := v.(activeMeta)
		if ok && m.Sidecar && m.StorageID == nodeID {
			ids = append(ids, k.(int))
		}
		return true
	})
	if len(ids) == 0 {
		return
	}
	for _, id := range ids {
		s.active.Delete(id)
		s.meta.Delete(id)
	}
	applog.Infof("[record-plan] 存储节点 %s 重启，重建旁路录制 %d 路", nodeID, len(ids))
	go s.tick()
}

func (s *Service) stopRecord(channelID int) {
	v, ok := s.meta.Load(channelID)
	s.active.Delete(channelID)
	s.meta.Delete(channelID)
	if !ok {
		return
	}
	m := v.(activeMeta)
	if m.Sidecar {
		if s.storageNode != nil {
			if node, err := s.storageNode.Resolve(m.StorageID); err == nil {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				_, _ = storagekit.NewClient(node.IP, node.HTTPPort, node.Secret).RecordStop(ctx, m.ChannelKey)
				cancel()
			}
		}
		s.stopSidecarSource(m.StartKind, m.ResourceID, m.DeviceID, m.ChannelID)
		applog.Infof("[record-plan] sidecar recording stop channel=%d channel_key=%s", channelID, m.ChannelKey)
		return
	}
	s.publish.DisableMP4(m.App, m.Stream)
	if err := s.play.StopPlay(m.DeviceID, m.ChannelID); err != nil {
		applog.Warnf("[record-plan] stop play failed channel=%d %s/%s: %v", channelID, m.DeviceID, m.ChannelID, err)
	} else {
		applog.Infof("[record-plan] recording stop channel=%d stream=%s/%s", channelID, m.App, m.Stream)
	}
}

func (s *Service) Add(name, storageNodeID string, items []domainrecordplan.Item) error {
	if len(items) == 0 {
		return fmt.Errorf("录制计划不可为空")
	}
	now := time.Now().Format("2006-01-02 15:04:05")
	plan := &domainrecordplan.Plan{Name: name, StorageNodeID: strings.TrimSpace(storageNodeID), CreateTime: now, UpdateTime: now}
	return s.repo.Create(plan, items)
}

func (s *Service) Update(id int, name, storageNodeID string, items []domainrecordplan.Item) error {
	plan, _, err := s.repo.GetByID(id)
	if err != nil {
		return err
	}
	plan.Name = name
	plan.StorageNodeID = strings.TrimSpace(storageNodeID)
	plan.UpdateTime = time.Now().Format("2006-01-02 15:04:05")
	return s.repo.Update(plan, items)
}

func (s *Service) Delete(id int) error {
	return s.repo.Delete(id)
}

func (s *Service) Get(id int) (*PlanView, error) {
	plan, items, err := s.repo.GetByID(id)
	if err != nil {
		return nil, err
	}
	return &PlanView{
		Plan:         *plan,
		PlanItemList: items,
		ChannelCount: s.repo.CountChannels(id),
	}, nil
}

func (s *Service) Query(page, count int, query string) ([]PlanView, int64, error) {
	rows, total, err := s.repo.List(page, count, query)
	if err != nil {
		return nil, 0, err
	}
	out := make([]PlanView, len(rows))
	for i, p := range rows {
		_, items, _ := s.repo.GetByID(p.ID)
		out[i] = PlanView{
			Plan:         p,
			PlanItemList: items,
			ChannelCount: s.repo.CountChannels(p.ID),
		}
	}
	return out, total, nil
}

func (s *Service) Link(param LinkParam) error {
	var err error
	if param.AllLink != nil {
		if *param.AllLink {
			err = s.repo.LinkAll(param.PlanID)
		} else {
			err = s.repo.UnlinkAll(param.PlanID)
		}
	} else if len(param.DeviceDbIds) > 0 {
		if param.PlanID == 0 {
			err = s.repo.UnlinkChannelsByDevice(param.DeviceDbIds)
		} else {
			err = s.repo.LinkChannelsByDevice(param.PlanID, param.DeviceDbIds)
		}
	} else {
		ids := param.ChannelIds
		if len(ids) == 0 {
			return fmt.Errorf("通道编号必须存在")
		}
		if param.PlanID == 0 {
			err = s.repo.UnlinkChannels(ids)
		} else {
			err = s.repo.LinkChannels(param.PlanID, ids)
		}
	}
	if err != nil {
		return err
	}
	go s.tick()
	return nil
}

func (s *Service) ChannelList(page, count, planID int, query string, hasLink *bool, online, channelType string) ([]domainrecordplan.ChannelRecord, int64, error) {
	return s.repo.ChannelList(page, count, planID, query, hasLink, online, channelType)
}

func (s *Service) Recording(app, stream string) bool {
	key := app + "/" + stream
	found := false
	s.active.Range(func(_, v any) bool {
		if v.(string) == key {
			found = true
			return false
		}
		return true
	})
	return found
}

func (s *Service) OnStreamDeparture(app, stream string) {
	key := app + "/" + stream
	var channelID int
	s.active.Range(func(k, v any) bool {
		if v.(string) == key {
			channelID = k.(int)
			return false
		}
		return true
	})
	if channelID == 0 {
		return
	}
	now := time.Now()
	weekDay := int(now.Weekday())
	if weekDay == 0 {
		weekDay = 7
	}
	index := now.Hour()*60 + now.Minute()
	channels, err := s.repo.QueryRecordingChannels(weekDay, index)
	if err != nil {
		s.stopRecord(channelID)
		return
	}
	var ch *domainrecordplan.ChannelRecord
	for i := range channels {
		if channels[i].ID == channelID {
			ch = &channels[i]
			break
		}
	}
	s.active.Delete(channelID)
	s.meta.Delete(channelID)
	s.publish.DisableMP4(app, stream)
	if ch == nil {
		return
	}
	go s.startRecord(*ch)
}
