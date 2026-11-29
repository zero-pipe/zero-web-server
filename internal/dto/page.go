package dto

type PageInfo[T any] struct {
	Total    int64 `json:"total"`
	List     []T   `json:"list"`
	PageNum  int   `json:"pageNum"`
	PageSize int   `json:"pageSize"`
	Pages    int   `json:"pages"`
}

func NewPageInfo[T any](list []T, total int64, page, count int) PageInfo[T] {
	if page <= 0 {
		page = 1
	}
	if count <= 0 {
		count = 15
	}
	pages := int(total) / count
	if int(total)%count > 0 {
		pages++
	}
	return PageInfo[T]{
		Total:    total,
		List:     list,
		PageNum:  page,
		PageSize: count,
		Pages:    pages,
	}
}

type StreamContent struct {
	App           string  `json:"app"`
	Stream        string  `json:"stream"`
	IP            string  `json:"ip"`
	Flv           string  `json:"flv"`
	WsFlv         string  `json:"ws_flv"`
	Hls           string  `json:"hls"`
	Rtmp          string  `json:"rtmp"`
	Rtsp          string  `json:"rtsp"`
	Rtc           string  `json:"rtc"`
	Rtcs          string  `json:"rtcs"`
	VideoCodec    string  `json:"videoCodec,omitempty"`
	AudioCodec    string  `json:"audioCodec,omitempty"`
	MediaServerID string  `json:"mediaServerId"`
	ServerID      string  `json:"serverId"`
	Progress      float64 `json:"progress"`
	Duration      float64 `json:"duration"`      // 云端录像点播总时长（毫秒），前端进度条用
	Mp4           string  `json:"mp4,omitempty"` // HTTP-MP4 直出（云录像优先）

	// 直播流生命周期观测字段（新增，向后兼容；web/旧客户端可忽略）。
	State     string `json:"state,omitempty"`     // STARTING | LIVE
	Ready     bool   `json:"ready"`               // 是否已出流可播
	SessionID string `json:"sessionId,omitempty"` // 本次取流会话 id，stop 时可带回
}

// LiveState 直播流状态观测（GET /resources/:id/live/state）。
type LiveState struct {
	State       string `json:"state"` // IDLE | STARTING | LIVE
	Ready       bool   `json:"ready"`
	SessionID   string `json:"sessionId,omitempty"`
	ReaderCount int    `json:"readerCount"`
	AliveSecond int64  `json:"aliveSecond"`
	VideoCodec  string `json:"videoCodec,omitempty"`
	AudioCodec  string `json:"audioCodec,omitempty"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
	CreateStamp uint64 `json:"createStamp,omitempty"`
	LastError   string `json:"lastError,omitempty"`
}

type AudioBroadcastResult struct {
	StreamInfo     *StreamContent `json:"streamInfo"`
	PlayStreamInfo *StreamContent `json:"playStreamInfo,omitempty"`
	Codec          string         `json:"codec"`
	App            string         `json:"app"`
	Stream         string         `json:"stream"`
}

type SyncStatus struct {
	Total    int    `json:"total"`
	Current  int    `json:"current"`
	SyncIng  bool   `json:"syncIng"`
	ErrorMsg string `json:"errorMsg"`
}
