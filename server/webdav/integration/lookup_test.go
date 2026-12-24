package integration

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
)

func TestWebDAVLookupStatus(t *testing.T) {
	ctx := context.WithValue(context.Background(), conf.UserKey, &model.User{BasePath: "/", Role: model.GENERAL})
	storage := &testStorage{list: func() []model.Obj { return nil }}
	h, mount := mountWebDAV(t, ctx, storage, false)

	for _, tt := range []struct {
		name    string
		listErr error
		status  int
	}{
		{name: "listing failed", listErr: errors.New("upstream temporarily unavailable"), status: http.StatusInternalServerError},
		{name: "missing object", status: http.StatusNotFound},
	} {
		t.Run(tt.name, func(t *testing.T) {
			storage.listErr = tt.listErr
			for _, method := range []string{http.MethodGet, http.MethodHead, "PROPFIND"} {
				req := httptest.NewRequest(method, mount+"/missing", nil).WithContext(ctx)
				req.Header.Set("Depth", "0")
				w := httptest.NewRecorder()
				h.ServeHTTP(w, req)
				if w.Code != tt.status {
					t.Errorf("%s: status = %d, want %d", method, w.Code, tt.status)
				}
			}
		})
	}
}
