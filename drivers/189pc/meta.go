package _189pc

import (
	"github.com/OpenListTeam/OpenList/v4/internal/driver"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

type Addition struct {
	LoginType    string `json:"login_type" type:"select" options:"password,qrcode" default:"password" required:"true"`
	Username     string `json:"username" required:"true"`
	Password     string `json:"password" required:"true"`
	VCode        string `json:"validate_code"`
	AccessToken  string `json:"access_token" required:"false"`
	RefreshToken string `json:"refresh_token" help:"To switch accounts, please clear this field"`
	driver.RootID
	OrderBy        string `json:"order_by" type:"select" options:"filename,filesize,lastOpTime" default:"filename"`
	OrderDirection string `json:"order_direction" type:"select" options:"asc,desc" default:"asc"`
	Type           string `json:"type" type:"select" options:"personal,family" default:"personal"`
	FamilyID       string `json:"family_id"`
	UploadMethod   string `json:"upload_method" type:"select" options:"stream,rapid,old" default:"stream"`
	UploadThread   string `json:"upload_thread" default:"3" help:"1<=thread<=32"`
	DownloadThread string `json:"download_thread" default:"8" help:"1<=thread<=128"`
	DownloadPartSize string `json:"download_part_size" default:"16" help:"Part size in MB, 1<=size<=64"`
	PreloadEnabled bool   `json:"preload_enabled" default:"false" help:"WebDAV播放时预取下一集头部(需本机代理)"`
	PreloadSize    string `json:"preload_size" default:"32" help:"预取大小(MB),1<=size<=256"`
	PreloadTrigger string `json:"preload_trigger" default:"50" help:"当前集播放进度达此百分比后触发,0-99,0=立即"`
	PreloadTailSize string `json:"preload_tail_size" default:"0" help:"额外预取下一集尾部大小(MB),0=关(用于moov/索引在文件尾的视频)"`
	FamilyTransfer bool   `json:"family_transfer"`
	RapidUpload    bool   `json:"rapid_upload"`
	NoUseOcr       bool   `json:"no_use_ocr"`
}

var config = driver.Config{
	Name:        "189CloudPC",
	DefaultRoot: "-11",
	CheckStatus: true,
}

func init() {
	op.RegisterDriver(func() driver.Driver {
		return &Cloud189PC{}
	})
}
