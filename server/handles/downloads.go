package handles

import (
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
)

// ActiveDownloads exposes transport counters only, never access URLs or headers.
func ActiveDownloads(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	common.SuccessResp(c, net.DownloadSnapshots())
}

func DownloadCache(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	common.SuccessResp(c, net.DownloadCacheSnapshot())
}

func ClearDownloadCache(c *gin.Context) {
	net.ClearDownloadCache()
	DownloadCache(c)
}
