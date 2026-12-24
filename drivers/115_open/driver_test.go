package _115_open

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	sdk "github.com/OpenListTeam/115-sdk-go"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

type tokenTestTransport func(*http.Request) (*http.Response, error)

func (transport tokenTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return transport(req)
}

func TestOpen115PersistsRefreshedCredentials(t *testing.T) {
	for _, tc := range []struct {
		name      string
		fields    string
		wantToken string
	}{
		{name: "missing refresh token", fields: `"access_token":"new-access"`, wantToken: "old-refresh"},
		{name: "rotated pair", fields: `"access_token":"new-access","refresh_token":"new-refresh"`, wantToken: "new-refresh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			database, err := gorm.Open(sqlite.Open(filepath.Join(dir, "storage.db")), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			pool, err := database.DB()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pool.Close() })
			conf.Conf = conf.DefaultConfig(dir)
			db.Init(database)

			d := &Open115{
				Storage:  model.Storage{Driver: "115 Open", MountPath: "/115-open-test", Addition: `{"access_token":"old-access","refresh_token":"old-refresh"}`},
				Addition: Addition{AccessToken: "old-access", RefreshToken: "old-refresh"},
			}
			if err := db.CreateStorage(&d.Storage); err != nil {
				t.Fatal(err)
			}

			d.client = sdk.New(sdk.WithAccessToken(d.Addition.AccessToken),
				sdk.WithRefreshToken(d.Addition.RefreshToken), sdk.WithOnRefreshToken(d.onTokenRefreshed))
			wantRefresh := "old-refresh"
			d.client.SetHttpClient(&http.Client{Transport: tokenTestTransport(func(req *http.Request) (*http.Response, error) {
				var body string
				switch req.URL.String() {
				case sdk.ApiRefreshToken:
					if err := req.ParseForm(); err != nil {
						return nil, err
					}
					if got := req.Form.Get("refresh_token"); got != wantRefresh {
						return nil, fmt.Errorf("refresh request token = %q, want %q", got, wantRefresh)
					}
					body = `{"code":0,"data":{` + tc.fields + `}}`
				case sdk.ApiUserInfo:
					if got := req.Header.Get("Authorization"); got != "Bearer new-access" {
						return nil, fmt.Errorf("user info authorization = %q, want Bearer new-access", got)
					}
					body = `{"state":true,"data":{}}`
				default:
					return nil, fmt.Errorf("unexpected SDK request: %s", req.URL)
				}
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
				}, nil
			})})

			ctx := context.Background()
			if _, err := d.client.RefreshToken(ctx); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetStorageById(d.ID)
			if err != nil {
				t.Fatal(err)
			}
			var addition Addition
			if err := json.Unmarshal([]byte(got.Addition), &addition); err != nil {
				t.Fatal(err)
			}
			if addition.AccessToken != "new-access" || addition.RefreshToken != tc.wantToken {
				t.Errorf("persisted tokens = %q, %q; want new-access, %q", addition.AccessToken, addition.RefreshToken, tc.wantToken)
			}
			if _, err := d.client.UserInfo(ctx); err != nil {
				t.Fatal(err)
			}
			wantRefresh = tc.wantToken
			if _, err := d.client.RefreshToken(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}
