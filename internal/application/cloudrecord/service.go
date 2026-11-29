package cloudrecord

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	storagenodeapp "zero-web-server/internal/application/storagenode"
	domaincloudrecord "zero-web-server/internal/domain/cloudrecord"
	"zero-web-server/internal/dto"
	"zero-web-server/internal/mediaurl"
	"zero-web-server/internal/port"
	"zero-web-server/internal/storagekit"
)

type Service struct {
	repo        domaincloudrecord.Repository
	media       port.MediaCluster
	storageNode *storagenodeapp.Service
	serverID    string
	sessions    sync.Map
	// channelStream 由装配层注入：通道库 id → 直播流名（<设备内码>_<通道内码>）。
	channelStream func(channelID int) (string, bool)
}

func NewService(repo domaincloudrecord.Repository, media port.MediaCluster, storageNode *storagenodeapp.Service, serverID string) *Service {
	return &Service{repo: repo, media: media, storageNode: storageNode, serverID: serverID}
}

// SetChannelStreamResolver 注入通道库 id → 流名的解析（zplayer 用通道 id 查片段）。
func (s *Service) SetChannelStreamResolver(fn func(channelID int) (string, bool)) {
	s.channelStream = fn
}

func (s *Service) OnRecordMp4(param RecordHookParam) error {
	mediaID := param.MediaServerID
	if mediaID == "" {
		if node, err := s.media.SelectMinimumLoad(context.Background()); err == nil {
			mediaID = node.ID()
		}
	}
	startMs, timeLenMs := normalizeRecordTimes(param.StartTime, param.TimeLen)
	playURL := strings.TrimSpace(param.URL)
	if playURL == "" {
		playURL = s.synthesizePlayURL(mediaID, param.FilePath)
	} else {
		playURL = s.rewritePlayURLHost(mediaID, playURL)
	}
	rec := &domaincloudrecord.Record{
		App:           param.App,
		Stream:        param.Stream,
		StartTime:     startMs,
		EndTime:       startMs + int64(timeLenMs),
		MediaServerID: mediaID,
		ServerID:      s.serverID,
		FileName:      param.FileName,
		Folder:        param.Folder,
		FilePath:      param.FilePath,
		PlayURL:       playURL,
		FileSize:      param.FileSize,
		TimeLen:       timeLenMs,
	}
	if param.CallID != "" {
		rec.CallID = param.CallID
	}
	return s.repo.Create(rec)
}

func normalizeRecordTimes(startSecOrMs int64, timeLenSecOrMs float64) (startMs int64, timeLenMs float64) {
	startMs = startSecOrMs
	startInSeconds := startMs > 0 && startMs < 1_000_000_000_000
	if startInSeconds {
		startMs *= 1000
	}
	timeLenMs = timeLenSecOrMs
	// 单位跟着 startTime 走：老记录 start 是秒、timeLen 也是秒，需要 ×1000；
	// zstorage 的 start 是 epoch 毫秒（>=1e12），timeLen 本来就是毫秒，绝不能
	// 再对 <100s 的毫秒时长 ×1000——否则 20~30 秒的短分段会显示成几小时、且回放
	// 区间被撑成小时级导致「查不到/放不了」。
	if startInSeconds && timeLenMs > 0 && timeLenMs < 100_000 {
		timeLenMs *= 1000
	}
	return startMs, timeLenMs
}

func normalizeCloudRecord(rec *domaincloudrecord.Record) {
	if rec == nil {
		return
	}
	startMs, timeLenMs := normalizeRecordTimes(rec.StartTime, rec.TimeLen)
	rec.StartTime = startMs
	rec.TimeLen = timeLenMs
	if rec.EndTime > 0 && rec.EndTime < 1_000_000_000_000 {
		rec.EndTime *= 1000
	}
	if rec.EndTime <= 0 && startMs > 0 {
		rec.EndTime = startMs + int64(timeLenMs)
	}
}

type RecordHookParam struct {
	App           string
	Stream        string
	FileName      string
	FilePath      string
	URL           string
	FileSize      int64
	Folder        string
	StartTime     int64
	TimeLen       float64
	CallID        string
	MediaServerID string
}

// RecordPsParam 是 zstorage on_record_ps 封口回调。
type RecordPsParam struct {
	StorageNodeID string
	Channel       string // channel_key = <设备内码>_<通道内码>
	Slot          int64
	StartTime     int64 // UTC ms
	EndTime       int64 // UTC ms
	DurationMs    int64
	FileSize      int64
	FilePath      string
	Status        int
}

// OnRecordPs 把 zstorage 封口的分段按 (node, slot) 幂等写入 zws_cloud_record。
func (s *Service) OnRecordPs(p RecordPsParam) error {
	if p.Channel == "" || p.Slot <= 0 {
		return fmt.Errorf("on_record_ps 缺 channel/slot")
	}
	startMs := p.StartTime
	if startMs > 0 && startMs < 1_000_000_000_000 {
		startMs *= 1000
	}
	endMs := p.EndTime
	if endMs > 0 && endMs < 1_000_000_000_000 {
		endMs *= 1000
	}
	if endMs <= 0 && p.DurationMs > 0 {
		endMs = startMs + p.DurationMs
	}
	timeLen := float64(endMs - startMs)
	if timeLen < 0 {
		timeLen = 0
	}
	rec := &domaincloudrecord.Record{
		App:             "live",
		Stream:          p.Channel,
		StartTime:       startMs,
		EndTime:         endMs,
		TimeLen:         timeLen,
		FileSize:        p.FileSize,
		FilePath:        p.FilePath,
		MediaServerID:   p.StorageNodeID,
		StorageNodeID:   p.StorageNodeID,
		ContainerFormat: "ps",
		SlotID:          p.Slot,
		Status:          p.Status,
		ServerID:        s.serverID,
	}
	if rec.Status == 0 {
		rec.Status = 2
	}
	return s.repo.UpsertPs(rec)
}

func (s *Service) List(page, count int, app, stream, query, callID, mediaServerID string, startTime, endTime int64, asc bool) ([]domaincloudrecord.Record, int64, error) {
	rows, total, err := s.repo.List(page, count, app, stream, query, callID, mediaServerID, startTime, endTime, asc)
	if err != nil {
		return nil, 0, err
	}
	for i := range rows {
		normalizeCloudRecord(&rows[i])
		s.ensurePlayURL(&rows[i])
	}
	return rows, total, nil
}

func (s *Service) DateList(app, stream, mediaServerID string, year, month int) ([]string, error) {
	return s.repo.DateList(app, stream, mediaServerID, year, month)
}

func (s *Service) Delete(ids []int) error {
	rows, err := s.repo.ListByIDs(ids)
	if err != nil {
		return err
	}
	for _, rec := range rows {
		if rec.FilePath == "" {
			continue
		}
		node, resolveErr := s.resolveForRecord(rec.MediaServerID)
		if resolveErr != nil || node == nil {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		_ = node.DeleteRecordFile(ctx, rec.FilePath)
		cancel()
	}
	return s.repo.Delete(ids)
}

// resolveForRecord 点播/拼 URL：优先在线节点，Ping 不通时仍用已登记配置（不阻断回放）。
func (s *Service) resolveForRecord(preferID string) (port.MediaEndpoint, error) {
	ctx := context.Background()
	if node, err := s.media.Resolve(ctx, preferID); err == nil {
		return node, nil
	}
	if node, err := s.media.SelectMinimumLoad(ctx); err == nil {
		return node, nil
	}
	if node, err := s.media.Lookup(ctx, preferID); err == nil {
		return node, nil
	}
	return s.media.Lookup(ctx, "")
}

func (s *Service) GetPlayPath(recordID int) (map[string]string, error) {
	rec, err := s.repo.GetByID(recordID)
	if err != nil {
		return nil, fmt.Errorf("录像不存在")
	}
	s.ensurePlayURL(rec)
	out := map[string]string{
		"filePath": rec.FilePath,
	}
	if rec.PlayURL != "" {
		out["playUrl"] = rec.PlayURL
		out["mp4"] = rec.PlayURL
	}
	node, err := s.resolveForRecord(rec.MediaServerID)
	if err != nil {
		if rec.PlayURL != "" {
			out["httpPath"] = rec.PlayURL
			out["httpsPath"] = rec.PlayURL
			out["download"] = rec.PlayURL
			return out, nil
		}
		return nil, err
	}
	base := node.BaseURL()
	download := fmt.Sprintf("%s/index/api/record/download?secret=%s&file_path=%s",
		base, url.QueryEscape(node.Secret()), url.QueryEscape(rec.FilePath))
	out["httpPath"] = download
	out["httpsPath"] = download
	out["download"] = download
	return out, nil
}

func (s *Service) LoadRecord(ctx context.Context, app, stream string, cloudRecordID int) (*dto.StreamContent, error) {
	_ = ctx
	rec, err := s.repo.GetByID(cloudRecordID)
	if err != nil {
		return nil, fmt.Errorf("录像不存在")
	}
	normalizeCloudRecord(rec)
	// PS 旁路录像：走存储节点回放（zstorage/playback/start）。
	if rec.StorageNodeID != "" && rec.SlotID > 0 {
		return s.loadPsRecord(rec, 0)
	}
	s.ensurePlayURL(rec)
	if rec.PlayURL == "" {
		return nil, fmt.Errorf("录像播放地址为空")
	}
	if app == "" {
		app = rec.App
	}
	if stream == "" {
		stream = rec.Stream
	}
	out := &dto.StreamContent{
		App:           app,
		Stream:        stream,
		Mp4:           rec.PlayURL,
		Flv:           rec.PlayURL,
		MediaServerID: rec.MediaServerID,
		ServerID:      s.serverID,
		Progress:      rec.TimeLen,
		Duration:      rec.TimeLen,
	}
	if node, err := s.resolveForRecord(rec.MediaServerID); err == nil && node != nil {
		out.IP = node.StreamIP()
		out.MediaServerID = node.ID()
	} else if u, parseErr := url.Parse(rec.PlayURL); parseErr == nil {
		out.IP = u.Hostname()
	}
	return out, nil
}

// loadPsRecord 打开存储节点上的槽位回放，返回与 ZMS 同构的出流地址。
// offsetMs 为段内相对毫秒（= 绝对起播时刻 - 段 StartTime）。
func (s *Service) loadPsRecord(rec *domaincloudrecord.Record, offsetMs int64) (*dto.StreamContent, error) {
	if s.storageNode == nil {
		return nil, fmt.Errorf("未配置存储节点服务")
	}
	node, err := s.storageNode.Resolve(rec.StorageNodeID)
	if err != nil || node == nil {
		return nil, fmt.Errorf("存储节点不可用: %s", rec.StorageNodeID)
	}
	if offsetMs < 0 {
		offsetMs = 0
	}
	client := storagekit.NewClient(node.IP, node.HTTPPort, node.Secret)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := client.PlaybackStart(ctx, rec.SlotID, rec.Stream, offsetMs)
	if err != nil {
		return nil, fmt.Errorf("存储节点回放失败: %w", err)
	}
	if resp.Code != 0 {
		return nil, fmt.Errorf("存储节点回放失败: %s", resp.Msg)
	}
	var data struct {
		App    string `json:"app"`
		Stream string `json:"stream"`
	}
	_ = json.Unmarshal(resp.Data, &data)
	app, stream := data.App, data.Stream
	if app == "" {
		app = "playback"
	}
	if stream == "" {
		stream = rec.Stream
	}
	urls := client.BuildMediaURLs(app, stream, node.HTTPPort, node.RTSPPort)
	return &dto.StreamContent{
		App: app, Stream: stream, IP: node.IP,
		Flv: urls["flv"], WsFlv: urls["ws_flv"], Rtsp: urls["rtsp"],
		MediaServerID: node.NodeID, ServerID: s.serverID,
		Progress: float64(offsetMs), Duration: rec.TimeLen,
	}, nil
}

func (s *Service) Speed(app, stream, mediaServerID string, speed int, schema string) error {
	_, _, _, _, _ = app, stream, mediaServerID, speed, schema
	return nil
}

func (s *Service) AddTask(app, stream, mediaServerID, startTime, endTime string) (string, error) {
	return "", fmt.Errorf("暂不支持云端录像合并任务")
}

func (s *Service) QueryTaskList(mediaServerID string, isEnd *bool) ([]any, error) {
	return []any{}, nil
}

func (s *Service) OnStreamStarted(app, stream string) {
	key := streamKey(app, stream)
	if v, ok := s.sessions.Load(key); ok {
		if ch, ok := v.(chan *dto.StreamContent); ok {
			node, _ := s.media.ResolveForStream(context.Background(), app, stream, "auto")
			select {
			case ch <- s.buildStreamContent(app, stream, node):
			default:
			}
		}
	}
}

func (s *Service) buildStreamContent(app, stream string, node port.MediaEndpoint) *dto.StreamContent {
	if node == nil {
		return &dto.StreamContent{App: app, Stream: stream, ServerID: s.serverID}
	}
	urls := node.PlayURLs(app, stream)
	return &dto.StreamContent{
		App: app, Stream: stream, IP: node.StreamIP(),
		Flv: urls["flv"], WsFlv: urls["ws"], Hls: urls["hls"],
		Rtmp: urls["rtmp"], Rtsp: urls["rtsp"],
		MediaServerID: node.ID(), ServerID: s.serverID,
	}
}

func (s *Service) ensurePlayURL(rec *domaincloudrecord.Record) {
	if rec == nil || rec.PlayURL != "" {
		return
	}
	rec.PlayURL = s.synthesizePlayURL(rec.MediaServerID, rec.FilePath)
}

func (s *Service) synthesizePlayURL(mediaServerID, filePath string) string {
	rel := filePathToRecordHTTPRel(filePath)
	if rel == "" {
		return ""
	}
	node, err := s.resolveForRecord(mediaServerID)
	if err != nil || node == nil {
		return ""
	}
	return strings.TrimRight(node.BaseURL(), "/") + "/" + rel
}

func (s *Service) rewritePlayURLHost(mediaServerID, playURL string) string {
	u, err := url.Parse(playURL)
	if err != nil || u.Path == "" {
		return playURL
	}
	node, err := s.resolveForRecord(mediaServerID)
	if err != nil || node == nil {
		return playURL
	}
	base := strings.TrimRight(node.BaseURL(), "/")
	return base + u.Path
}

func filePathToRecordHTTPRel(filePath string) string {
	if filePath == "" {
		return ""
	}
	norm := strings.ReplaceAll(filePath, "\\", "/")
	idx := strings.Index(norm, "/record/")
	if idx >= 0 {
		return strings.TrimPrefix(norm[idx:], "/")
	}
	if strings.HasPrefix(norm, "record/") {
		return norm
	}
	if strings.HasPrefix(norm, "./record/") {
		return norm[2:]
	}
	return ""
}

func streamKey(app, stream string) string { return app + "/" + stream }

// ---- 播放器回放链路：按内码查片段 + 绝对时间起播/拖动 ----

// SegmentView 是播放器回放时间轴上的一个云端片段（PS 或 MP4）。
type SegmentView struct {
	RecordID   int    `json:"recordId"`
	Stream     string `json:"stream"`
	StartTime  int64  `json:"startTime"` // 绝对 ms
	EndTime    int64  `json:"endTime"`   // 绝对 ms
	DurationMs int64  `json:"durationMs"`
	Container  string `json:"container"` // ps | mp4
	Size       int64  `json:"size"`
	Online     bool   `json:"online"`
}

// Segments 按通道内码查云端片段（PS+MP4，按开始时间升序）。空=无录像。
func (s *Service) Segments(devCode, chCode string, startMs, endMs int64) ([]SegmentView, error) {
	stream := mediaurl.LiveStream(devCode, chCode)
	if stream == "" {
		return nil, fmt.Errorf("设备/通道内码缺失")
	}
	return s.segmentsByStream(stream, startMs, endMs)
}

// SegmentsByChannelID 按通道库 id 查云端片段（zplayer 用）。由注入的解析器映射到流名。
func (s *Service) SegmentsByChannelID(channelID int, startMs, endMs int64) ([]SegmentView, error) {
	if s.channelStream == nil {
		return nil, fmt.Errorf("未配置通道解析器")
	}
	stream, ok := s.channelStream(channelID)
	if !ok || stream == "" {
		return nil, fmt.Errorf("通道不存在或无内码")
	}
	return s.segmentsByStream(stream, startMs, endMs)
}

func (s *Service) segmentsByStream(stream string, startMs, endMs int64) ([]SegmentView, error) {
	rows, err := s.repo.ListSegments(stream, startMs, endMs)
	if err != nil {
		return nil, err
	}
	out := make([]SegmentView, 0, len(rows))
	for i := range rows {
		r := rows[i]
		normalizeCloudRecord(&r)
		container := r.ContainerFormat
		if container == "" {
			if r.SlotID > 0 {
				container = "ps"
			} else {
				container = "mp4"
			}
		}
		out = append(out, SegmentView{
			RecordID: r.ID, Stream: r.Stream, StartTime: r.StartTime, EndTime: r.EndTime,
			DurationMs: r.EndTime - r.StartTime, Container: container, Size: r.FileSize, Online: true,
		})
	}
	return out, nil
}

// getRecord 取记录并按需归一化时间。
func (s *Service) getRecord(id int) (*domaincloudrecord.Record, error) {
	rec, err := s.repo.GetByID(id)
	if err != nil || rec == nil {
		return nil, fmt.Errorf("录像不存在")
	}
	normalizeCloudRecord(rec)
	return rec, nil
}

// playbackSessionKey 返回 zstorage 回放会话的 (app, stream)：与 loadPsRecord 起流时一致。
func psSessionKey(rec *domaincloudrecord.Record) (string, string) {
	return "playback", fmt.Sprintf("%s_%d", rec.Stream, rec.SlotID)
}

// StartByRecord 播放器起播：PS 走 zstorage（offset=绝对时刻-段起始），MP4 走原 ZMS 路径。
func (s *Service) StartByRecord(recordID int, absStartMs int64) (*dto.StreamContent, error) {
	rec, err := s.getRecord(recordID)
	if err != nil {
		return nil, err
	}
	if rec.StorageNodeID != "" && rec.SlotID > 0 {
		off := int64(0)
		if absStartMs > 0 {
			off = absStartMs - rec.StartTime
		}
		return s.loadPsRecord(rec, off)
	}
	return s.LoadRecord(context.Background(), rec.App, rec.Stream, recordID)
}

// StopByRecord 关闭回放（PS 关闭 zstorage 会话）。
func (s *Service) StopByRecord(recordID int) error {
	rec, err := s.getRecord(recordID)
	if err != nil {
		return err
	}
	if rec.StorageNodeID == "" || rec.SlotID <= 0 {
		return nil
	}
	node, err := s.storageNode.Resolve(rec.StorageNodeID)
	if err != nil || node == nil {
		return nil
	}
	app, stream := psSessionKey(rec)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, _ = storagekit.NewClient(node.IP, node.HTTPPort, node.Secret).PlaybackStop(ctx, app, stream)
	return nil
}

// ClipView 报警/事件回放：zstorage 直读 FLV 片段（以事件时刻 T 前后裁剪）。
// 前端拿到 flv/wsFlv 直接用 jessibuca 播放，无需起 RTSP 回放会话。
type ClipView struct {
	Available    bool   `json:"available"`
	Reason       string `json:"reason,omitempty"`
	Flv          string `json:"flv,omitempty"`
	WsFlv        string `json:"wsFlv,omitempty"`
	Stream       string `json:"stream,omitempty"`
	SlotID       int64  `json:"slotId,omitempty"`
	SegmentStart int64  `json:"segmentStart,omitempty"` // 绝对 ms
	SegmentEnd   int64  `json:"segmentEnd,omitempty"`   // 绝对 ms
	AtMs         int64  `json:"atMs"`
	RelStartMs   int64  `json:"relStartMs"` // 相对槽位起点
	RelEndMs     int64  `json:"relEndMs"`
}

// ClipByChannelID 计算覆盖时刻 atMs 的 zstorage 直读 FLV 片段 URL：
//   http://<node>/playback/<stream>_<slot>.flv?start=<relStart>&end=<relEnd>
// padMs 为事件前后各取的毫秒（缺省 10s），自动裁剪到槽位边界内。
func (s *Service) ClipByChannelID(channelID int, atMs, padMs int64) (*ClipView, error) {
	if s.channelStream == nil {
		return nil, fmt.Errorf("未配置通道解析器")
	}
	stream, ok := s.channelStream(channelID)
	if !ok || stream == "" {
		return nil, fmt.Errorf("通道不存在或无内码")
	}
	if atMs <= 0 {
		return nil, fmt.Errorf("缺少事件时间(at)")
	}
	if padMs <= 0 {
		padMs = 10000
	}
	rows, err := s.repo.ListSegments(stream, atMs-padMs, atMs+padMs)
	if err != nil {
		return nil, err
	}
	var pick *domaincloudrecord.Record
	for i := range rows {
		if rows[i].StartTime <= atMs && atMs <= rows[i].EndTime {
			pick = &rows[i]
			break
		}
	}
	if pick == nil && len(rows) > 0 {
		best := int64(1) << 62
		for i := range rows {
			if d := absInt64(rows[i].StartTime - atMs); d < best {
				best = d
				pick = &rows[i]
			}
		}
	}
	if pick == nil {
		return &ClipView{Available: false, Reason: "该时段无云端录像", AtMs: atMs}, nil
	}
	normalizeCloudRecord(pick)
	if pick.SlotID <= 0 || pick.StorageNodeID == "" {
		return &ClipView{Available: false, Reason: "该片段非槽位录像，暂不支持直读回放", AtMs: atMs}, nil
	}
	if s.storageNode == nil {
		return &ClipView{Available: false, Reason: "未配置存储节点", AtMs: atMs}, nil
	}
	node, err := s.storageNode.Resolve(pick.StorageNodeID)
	if err != nil || node == nil {
		return &ClipView{Available: false, Reason: "存储节点不可用", AtMs: atMs}, nil
	}
	durMs := pick.EndTime - pick.StartTime
	if durMs <= 0 && pick.TimeLen > 0 {
		durMs = int64(pick.TimeLen * 1000)
	}
	if durMs <= 0 {
		durMs = padMs * 2
	}
	relStart := clampInt64(atMs-padMs-pick.StartTime, 0, durMs)
	relEnd := clampInt64(atMs+padMs-pick.StartTime, 0, durMs)
	if relEnd <= relStart {
		relEnd = clampInt64(relStart+1000, 0, durMs)
	}
	host := fmt.Sprintf("%s:%d", node.IP, node.HTTPPort)
	path := fmt.Sprintf("/playback/%s_%d.flv", pick.Stream, pick.SlotID)
	q := fmt.Sprintf("?start=%d&end=%d", relStart, relEnd)
	return &ClipView{
		Available:    true,
		Flv:          "http://" + host + path + q,
		WsFlv:        "ws://" + host + path + q,
		Stream:       pick.Stream,
		SlotID:       pick.SlotID,
		SegmentStart: pick.StartTime,
		SegmentEnd:   pick.EndTime,
		AtMs:         atMs,
		RelStartMs:   relStart,
		RelEndMs:     relEnd,
	}, nil
}

func absInt64(v int64) int64 {
	if v < 0 {
		return -v
	}
	return v
}

func clampInt64(v, lo, hi int64) int64 {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}
