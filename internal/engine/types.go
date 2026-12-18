package engine

import "time"

// Status 是任务生命周期状态。
type Status string

const (
	StatusQueued      Status = "queued"
	StatusDownloading Status = "downloading"
	StatusPaused      Status = "paused"
	StatusCompleted   Status = "completed"
	StatusFailed      Status = "failed"
	StatusCanceled    Status = "canceled"
)

// Options 是创建任务时的参数（后续可通过 Patch 修改部分字段）。
type Options struct {
	Connections      int               `json:"connections"`
	MinSegmentSize   int64             `json:"minSegmentSize"`
	SpeedLimit       int64             `json:"speedLimit"` // 字节/秒，0 不限
	SHA256           string            `json:"sha256,omitempty"`
	Retries          int               `json:"retries"`
	Dir              string            `json:"dir"`
	Name             string            `json:"name,omitempty"`
	Headers          map[string]string `json:"headers,omitempty"`
	Proxy            string            `json:"proxy,omitempty"`
	UserAgent        string            `json:"userAgent,omitempty"`
	Priority         int               `json:"priority,omitempty"`
	VerifyResume     bool              `json:"verifyResume,omitempty"`
	Mirrors          []string          `json:"mirrors,omitempty"`
	Checksum         string            `json:"checksum,omitempty"`  // 裸 hex / algo:hex / SRI（md5.sha1/sha256/sha512）
	TimeoutMs        int64             `json:"timeoutMs,omitempty"` // 单任务超时
	CleanupOnFailure bool              `json:"cleanupOnFailure,omitempty"`
	AutoMirror       bool              `json:"autoMirror,omitempty"`
	BTPeers          []string          `json:"btPeers,omitempty"`          // 手动 peer "host:port"
	BTListenPort     int               `json:"btListenPort,omitempty"`     // 0 = 随机
	AutoProxy        bool              `json:"autoProxy,omitempty"`        // 境外走代理、境内直连
	BTFiles          []int             `json:"btFiles,omitempty"`          // 只下载这些文件（默认全部）
	BTSeed           bool              `json:"btSeed,omitempty"`           // 下载完成后做种
	BTSeedTimeMs     int64             `json:"btSeedTimeMs,omitempty"`     // 做种时长（0=不限，靠 ratio）
	BTSeedRatio      float64           `json:"btSeedRatio,omitempty"`      // 分享率达到即停（0=默认 1.0）
	ED2KServers      []string          `json:"ed2kServers,omitempty"`      // ED2K server 列表（空 = 默认）
	ED2KDHTNodes     []string          `json:"ed2kDhtNodes,omitempty"`     // ED2K DHT bootstrap 节点
	HTTP2            bool              `json:"http2,omitempty"`            // 允许 HTTP/2（默认 HTTP/1.1：并发 Range 更快）
	ED2KServerMetURL string            `json:"ed2kServerMetURL,omitempty"` // 默认 upd.emule-security.org/server.met
	ED2KNodesDatURL  string            `json:"ed2kNodesDatURL,omitempty"`  // 默认 upd.emule-security.org/nodes.dat
	MaxBandwidth     int64             `json:"maxBandwidth,omitempty"`     // HLS 选码率/DASH 选表示时的带宽上限（bps，0=最高）
	HTTPMode         string            `json:"httpMode,omitempty"`         // HTTP 协议：空/auto=按测速自动选，h2=强制 HTTP/2，h1=强制 HTTP/1.1
}

// Segment 是一段连续的下载区间。Done 表示从 Begin 起已写入的字节数。
type Segment struct {
	Begin    int64  `json:"begin"`
	End      int64  `json:"end"`
	Done     int64  `json:"done"`
	Complete bool   `json:"complete"`
	Hash     string `json:"hash,omitempty"` // 该段 SHA-256（VerifyResume 时记录/校验）

	// 运行期字段（不持久化）
	worker    int       `json:"-"`
	startedAt time.Time `json:"-"`
	startDone int64     `json:"-"`
}

// SegmentTotal 返回该段总字节数。
func (s *Segment) SegmentTotal() int64 { return s.End - s.Begin + 1 }

// Remain 返回该段剩余字节数。
func (s *Segment) Remain() int64 { return s.End - (s.Begin + s.Done) + 1 }

// Task 是一个下载任务的全部持久化状态。
// 运行期字段（如速度）不在这里，见 Event / Snapshot。
type Task struct {
	ID            string     `json:"id"`
	URL           string     `json:"url"`
	Mirrors       []string   `json:"mirrors,omitempty"`
	Dir           string     `json:"dir"`
	Name          string     `json:"name"`
	Total         int64      `json:"total"`
	ETag          string     `json:"etag,omitempty"`
	LastModified  string     `json:"lastModified,omitempty"`
	SupportsRange bool       `json:"supportsRange"`
	Protocol      string     `json:"protocol,omitempty"`
	Files         []string   `json:"files,omitempty"` // 多文件输出（如 DASH 音视频分离）
	Downloaded    int64      `json:"downloaded,omitempty"`
	Segments      []Segment  `json:"segments,omitempty"`
	Status        Status     `json:"status"`
	Error         string     `json:"error,omitempty"`
	SHA256        string     `json:"sha256,omitempty"`
	Verified      *bool      `json:"verified,omitempty"`
	Options       Options    `json:"options"`
	CreatedAt     time.Time  `json:"createdAt"`
	StartedAt     *time.Time `json:"startedAt,omitempty"`
	CompletedAt   *time.Time `json:"completedAt,omitempty"`
}

// Event 是内核推给外层的结构化事件（NDJSON 一行一条）。
type Event struct {
	Type      string  `json:"ev"` // progress | state | log | done
	ID        string  `json:"id"`
	Status    Status  `json:"status,omitempty"`
	Total     int64   `json:"total,omitempty"`
	Done      int64   `json:"done,omitempty"`
	Speed     float64 `json:"speed,omitempty"`
	Error     string  `json:"error,omitempty"`
	ElapsedMs int64   `json:"elapsedMs,omitempty"`
	Message   string  `json:"message,omitempty"`
}
