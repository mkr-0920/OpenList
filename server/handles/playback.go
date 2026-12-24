package handles

import (
	"errors"
	"net/http"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/fs"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/net"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/server/common"
	"github.com/gin-gonic/gin"
)

const playbackNotFound = "Playback session not found"

func PlaybackCapabilities(c *gin.Context) {
	common.SuccessResp(c, gin.H{"version": 1, "buffer_guided_scheduling": true})
}

func PlaybackStart(c *gin.Context) {
	var req struct {
		Path   string `json:"path"`
		Client string `json:"client"`
	}
	if err := c.ShouldBindJSON(&req); err != nil || !strings.HasPrefix(req.Path, "/") {
		common.ErrorStrResp(c, "An absolute playback path is required", http.StatusBadRequest)
		return
	}
	if strings.TrimSpace(req.Client) == "" || utf8.RuneCountInString(req.Client) > 64 || strings.ContainsFunc(req.Client, unicode.IsControl) {
		common.ErrorStrResp(c, "A client name of up to 64 characters without control characters is required", http.StatusBadRequest)
		return
	}
	ctx := c.Request.Context()
	user := ctx.Value(conf.UserKey).(*model.User)
	if !user.CanWebdavRead() {
		common.ErrorStrResp(c, "WebDAV read permission is required", http.StatusForbidden)
		return
	}
	filePath, err := user.JoinPath(req.Path)
	if err != nil {
		common.ErrorStrResp(c, "Invalid playback path", http.StatusForbidden)
		return
	}
	meta, err := op.GetNearestMeta(filePath)
	if err != nil && !errors.Is(err, errs.MetaNotFound) {
		common.ErrorStrResp(c, "Failed to verify playback path", http.StatusInternalServerError)
		return
	}
	if !common.CanAccess(user, meta, filePath, "") {
		common.ErrorStrResp(c, "Playback path is not accessible", http.StatusForbidden)
		return
	}
	file, err := fs.Get(ctx, filePath, &fs.GetArgs{NoLog: true})
	if err != nil || file.IsDir() {
		common.ErrorStrResp(c, "Playback file not found", http.StatusNotFound)
		return
	}

	token := net.StartPlaybackSession(user, filePath, req.Client)
	if token == "" {
		common.ErrorStrResp(c, "Too many playback sessions", http.StatusTooManyRequests)
		return
	}
	common.SuccessResp(c, gin.H{"session_id": token, "heartbeat_seconds": net.PlaybackHeartbeatSeconds})
}

func PlaybackHeartbeat(c *gin.Context) {
	var req struct {
		SessionID string `json:"session_id"`
		net.PlaybackProgress
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorStrResp(c, "Invalid playback heartbeat", http.StatusBadRequest)
		return
	}
	switch req.State {
	case "opening", "playing", "paused", "buffering":
	default:
		common.ErrorStrResp(c, "Invalid playback state", http.StatusBadRequest)
		return
	}
	for _, value := range []*float64{req.PositionSeconds, req.DurationSeconds, req.BufferSeconds} {
		if value != nil && *value < 0 {
			common.ErrorStrResp(c, "Playback times must not be negative", http.StatusBadRequest)
			return
		}
	}
	if req.MediaBitrateBPS != nil && *req.MediaBitrateBPS < 0 {
		common.ErrorStrResp(c, "Playback bitrate must not be negative", http.StatusBadRequest)
		return
	}
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	snapshot, ok := net.PlaybackHeartbeat(user, req.SessionID, req.PlaybackProgress)
	if !ok {
		common.ErrorStrResp(c, playbackNotFound, http.StatusNotFound)
		return
	}
	common.SuccessResp(c, snapshot)
}

func PlaybackStats(c *gin.Context) {
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	snapshot, ok := net.PlaybackStats(user, c.Query("session_id"))
	if !ok {
		common.ErrorStrResp(c, playbackNotFound, http.StatusNotFound)
		return
	}
	common.SuccessResp(c, snapshot)
}

func PlaybackStop(c *gin.Context) {
	var req struct {
		SessionID string `json:"session_id"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		common.ErrorStrResp(c, "Invalid playback stop request", http.StatusBadRequest)
		return
	}
	user := c.Request.Context().Value(conf.UserKey).(*model.User)
	if !net.StopPlaybackSession(user, req.SessionID) {
		common.ErrorStrResp(c, playbackNotFound, http.StatusNotFound)
		return
	}
	common.SuccessResp(c)
}

func PlaybackSessions(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	common.SuccessResp(c, net.PlaybackSessions())
}
