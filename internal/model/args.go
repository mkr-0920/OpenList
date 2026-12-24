package model

import (
	"context"
	"io"
	"net/http"
	"time"

	"github.com/OpenListTeam/OpenList/v4/pkg/http_range"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

type ListArgs struct {
	ReqPath            string
	S3ShowPlaceholder  bool
	Refresh            bool
	WithStorageDetails bool
	SkipHook           bool
}

type LinkArgs struct {
	IP       string
	Header   http.Header
	Type     string
	Redirect bool
}

// DownloadPolicy contains only public driver metadata, never mount paths or URLs.
type DownloadPolicy struct {
	Driver                         string
	StableContent                  bool
	Adaptive                       bool
	MinConcurrency, MaxConcurrency int
}

type Link struct {
	URL         string        `json:"url"`    // most common way
	Header      http.Header   `json:"header"` // needed header (for url)
	RangeReader RangeReaderIF `json:"-"`      // recommended way if can't use URL

	Source         *Storage  `json:"-"` // resolved provider instance of this link
	SourceModified time.Time `json:"-"` // configuration version when the link was opened

	Expiration *time.Duration // local cache expiration; not transferred by Clone

	//for accelerating request, use multi-thread downloading
	Concurrency    int                                                             `json:"concurrency"`
	DownloadPolicy DownloadPolicy                                                  `json:"-"`
	Refresh        func(context.Context, string, int) (string, http.Header, error) `json:"-"`
	PartSize       int                                                             `json:"part_size"`
	ContentLength  int64                                                           `json:"content_length"` // 转码视频、缩略图

	// WebDAV 播放时预取下一集头部使用:PreloadSize 为要预取的字节数(0=关闭),
	// PreloadDuration 为要预取的播放时长秒数(0=按大小预取),优先于 PreloadSize,
	// 但下一集缺少时长元数据时自动回退到 PreloadSize,
	// PreloadTrigger 为触发预取的当前集播放进度百分比(0-99,0=立即),
	// PreloadTailSize 为额外预取的尾部字节数(0=关闭,用于 moov/索引在文件尾的视频)
	PreloadSize     int `json:"preload_size"`
	PreloadDuration int `json:"preload_duration"`
	PreloadTrigger  int `json:"preload_trigger"`
	PreloadTailSize int `json:"preload_tail_size"`

	utils.SyncClosers `json:"-"`
	// 如果SyncClosers中的资源被关闭后Link将不可用，则此值应为 true
	RequireReference bool `json:"-"`
}

// Clone transfers ownership of l without inheriting its cache expiration.
func (l *Link) Clone() *Link {
	return &Link{
		URL:              l.URL,
		Source:           l.Source,
		SourceModified:   l.SourceModified,
		Header:           l.Header,
		RangeReader:      l.RangeReader,
		Concurrency:      l.Concurrency,
		DownloadPolicy:   l.DownloadPolicy,
		Refresh:          l.Refresh,
		PartSize:         l.PartSize,
		ContentLength:    l.ContentLength,
		PreloadSize:      l.PreloadSize,
		PreloadDuration:  l.PreloadDuration,
		PreloadTrigger:   l.PreloadTrigger,
		PreloadTailSize:  l.PreloadTailSize,
		SyncClosers:      utils.NewSyncClosers(l),
		RequireReference: l.RequireReference,
	}
}

type OtherArgs struct {
	Obj    Obj
	Method string
	Data   interface{}
}

type FsOtherArgs struct {
	Path   string      `json:"path" form:"path"`
	Method string      `json:"method" form:"method"`
	Data   interface{} `json:"data" form:"data"`
}

type ArchiveArgs struct {
	Password string
	LinkArgs
}

type ArchiveInnerArgs struct {
	ArchiveArgs
	InnerPath string
}

type ArchiveMetaArgs struct {
	ArchiveArgs
	Refresh bool
}

type ArchiveListArgs struct {
	ArchiveInnerArgs
	Refresh bool
}

type ArchiveDecompressArgs struct {
	ArchiveInnerArgs
	CacheFull     bool
	PutIntoNewDir bool
	Overwrite     bool
}

type SharingListArgs struct {
	Refresh bool
	Pwd     string
}

type SharingArchiveMetaArgs struct {
	ArchiveMetaArgs
	Pwd string
}

type SharingArchiveListArgs struct {
	ArchiveListArgs
	Pwd string
}

type SharingLinkArgs struct {
	Pwd string
	LinkArgs
}

type RangeReaderIF interface {
	RangeRead(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error)
}

type RangeReadCloserIF interface {
	RangeReaderIF
	utils.ClosersIF
}

var _ RangeReadCloserIF = (*RangeReadCloser)(nil)

type RangeReadCloser struct {
	RangeReader RangeReaderIF
	utils.Closers
}

func (r *RangeReadCloser) RangeRead(ctx context.Context, httpRange http_range.Range) (io.ReadCloser, error) {
	rc, err := r.RangeReader.RangeRead(ctx, httpRange)
	r.Add(rc)
	return rc, err
}
