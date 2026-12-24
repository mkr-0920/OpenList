package quark

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	Cookie string `json:"cookie" required:"true"`
	driver.RootID
	OrderBy               string `json:"order_by" type:"select" options:"none,file_type,file_name,updated_at" default:"none"`
	OrderDirection        string `json:"order_direction" type:"select" options:"asc,desc" default:"asc"`
	UseTransCodingAddress bool   `json:"use_transcoding_address" help:"You can watch the transcoded video and support 302 redirection" required:"true" default:"false"`
	OnlyListVideoFile     bool   `json:"only_list_video_file" default:"false"`
	DownloadThread        string `json:"download_thread" default:"3" help:"1<=thread<=32"`
	driver.DownloadSettings
	DownloadPartSize      string `json:"download_part_size" default:"10" help:"Part size in MB, 1<=size<=64"`
	PreloadEnabled        bool   `json:"preload_enabled" default:"false" help:"WebDAV播放时预取下一集头部(需本机代理)"`
	PreloadMode           string `json:"preload_mode" type:"select" options:"size,duration" default:"size" help:"预取量的计算方式:size=固定大小; duration=按播放时长折算(需文件带时长元数据,取不到时自动回退到size)"`
	PreloadSize           string `json:"preload_size" default:"32" help:"预取大小(MB),1<=size<=256。mode=size 时生效,也是 mode=duration 取不到时长时的回退值"`
	PreloadDuration       string `json:"preload_duration" default:"10" help:"预取时长(分钟),1<=min<=60。仅 mode=duration 时生效,按全片平均码率折算为字节数"`
	PreloadTrigger        string `json:"preload_trigger" default:"50" help:"当前集播放进度达此百分比后触发,0-99,0=立即"`
	PreloadTailSize       string `json:"preload_tail_size" default:"0" help:"额外预取下一集尾部大小(MB),0=关(用于moov/索引在文件尾的视频)"`
	AdditionVersion       int
}

type Conf struct {
	ua      string
	referer string
	api     string
	pr      string
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &QuarkOrUC{
			config: driver.Config{
				Name:              "Quark",
				DefaultRoot:       "0",
				NoOverwriteUpload: true,
			},
			conf: Conf{
				ua:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) quark-cloud-drive/2.5.20 Chrome/100.0.4896.160 Electron/18.3.5.4-b478491100 Safari/537.36 Channel/pckk_other_ch",
				referer: "https://pan.quark.cn",
				api:     "https://drive.quark.cn/1/clouddrive",
				pr:      "ucpro",
			},
		}
	})
	op.RegisterDriver(func() driver.Driver {
		return &QuarkOrUC{
			config: driver.Config{
				Name:              "UC",
				OnlyProxy:         true,
				DefaultRoot:       "0",
				NoOverwriteUpload: true,
			},
			conf: Conf{
				ua:      "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) uc-cloud-drive/2.5.20 Chrome/100.0.4896.160 Electron/18.3.5.4-b478491100 Safari/537.36 Channel/pckk_other_ch",
				referer: "https://drive.uc.cn",
				api:     "https://pc-api.uc.cn/1/clouddrive",
				pr:      "UCBrowser",
			},
		}
	})
}
