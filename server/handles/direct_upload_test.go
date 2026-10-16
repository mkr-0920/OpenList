package handles

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/pkg/utils"
)

func TestDirectUploadRejectsUnauthorizedDestinations(t *testing.T) {
	root, _ := prepareBackslashTraversalFs(t)
	user := setupBackslashTraversalTest(t, root, 0)
	addition, err := utils.Json.MarshalToString(map[string]string{"root_folder_path": t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	id, err := op.CreateStorage(context.Background(), model.Storage{
		Driver: "Local", MountPath: "/team/a/writable/nested", Addition: addition,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := op.DeleteStorageById(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	for _, tc := range []struct {
		name       string
		fileName   string
		permission int32
	}{
		{name: "no write permission", fileName: "video.mp4"},
		{name: "parent traversal", fileName: "../outside.mp4", permission: 1 << 3},
		{name: "windows traversal", fileName: `..\outside.mp4`, permission: 1 << 3},
		{name: "nested mount", fileName: "nested", permission: 1 << 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			user.Permission = tc.permission
			rec := invokeHandler(t, user, FsGetDirectUploadInfoReq{
				Path: "/writable", FileName: tc.fileName, FileSize: 1024, Tool: "HttpDirect",
			}, FsGetDirectUploadInfo)
			var resp struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatal(err)
			}
			if resp.Code != 403 {
				t.Fatalf("unauthorized upload returned %s, want code 403", rec.Body.String())
			}
		})
	}
}
