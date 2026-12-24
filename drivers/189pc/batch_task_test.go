package _189pc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/go-resty/resty/v2"
)

type batchTaskTransport func(*http.Request) (*http.Response, error)

func (f batchTaskTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestBatchTaskTerminalStatus(t *testing.T) {
	for _, tt := range []struct {
		name   string
		status int
		failed int
	}{
		{name: "complete", status: 4},
		{name: "failed items", status: 4, failed: 2},
		{name: "conflict", status: 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			checked := false
			y := &Cloud189PC{
				tokenInfo: &AppSessionResp{},
				client: resty.New().SetTransport(batchTaskTransport(func(req *http.Request) (*http.Response, error) {
					var body string
					switch req.URL.Path {
					case "/batch/createBatchTask.action":
						checked = false
						body = `{"taskId":"test-task"}`
					case "/batch/checkBatchTask.action":
						if checked {
							return nil, fmt.Errorf("terminal batch status %d was polled again", tt.status)
						}
						checked = true
						body = fmt.Sprintf(`{"taskStatus":%d,"failedCount":%d}`, tt.status, tt.failed)
					default:
						return nil, fmt.Errorf("unexpected batch endpoint %q", req.URL.Path)
					}
					return &http.Response{
						StatusCode: http.StatusOK,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
					}, nil
				})),
			}

			err := y.WaitBatchTask("DELETE", "test-task", 0)
			if tt.status == 2 {
				if err != ErrIsConflict {
					t.Errorf("wait for conflicting batch: got %v, want %v", err, ErrIsConflict)
				}
				return
			}

			src := &model.Object{ID: "file", Name: "sample.txt"}
			dst := &model.Object{ID: "folder", IsFolder: true}
			copyErr := y.SaveFamilyFileToPersonCloud(context.Background(), "family", src, dst, false)
			if tt.failed == 0 {
				if err != nil || copyErr != nil {
					t.Fatalf("completed batches: delete error = %v, copy error = %v; want nil", err, copyErr)
				}
			} else {
				if want := "189pc DELETE batch task test-task finished with 2 failed"; err == nil || err.Error() != want {
					t.Errorf("delete batch: got %v, want %q", err, want)
				}
				if want := "189pc COPY batch task test-task finished with 2 failed"; copyErr == nil || copyErr.Error() != want {
					t.Errorf("copy batch: got %v, want %q", copyErr, want)
				}
			}
		})
	}
}
