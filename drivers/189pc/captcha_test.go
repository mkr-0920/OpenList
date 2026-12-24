package _189pc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/glebarez/sqlite"
	"github.com/go-resty/resty/v2"
	"gorm.io/gorm"
)

type captchaTransport func(*http.Request) (*http.Response, error)

func (f captchaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestPasswordCaptchaContinuesLoginSession(t *testing.T) {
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

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	publicKey, err := x509.MarshalPKIXPublicKey(&key.PublicKey)
	if err != nil {
		t.Fatal(err)
	}

	var images [2]string
	for i := range images {
		img := image.NewGray(image.Rect(0, 0, 1, 1))
		img.SetGray(0, 0, color.Gray{Y: byte(i)})
		var data bytes.Buffer
		if err := png.Encode(&data, img); err != nil {
			t.Fatal(err)
		}
		images[i] = data.String()
	}

	const (
		authPage      = AUTH_URL + "/api/logbox/separate/web/index.html?lt=fixture-lt&reqId=fixture-request"
		captchaToken  = "fixture+token"
		sessionCookie = "fixture-session"
		redirectURL   = WEB_URL + "/fixture-completed"
	)
	portalRequests, submits, imageRequests, smsSends, smsSubmits := 0, 0, 0, 0, 0
	var fingerprint, encryptedUser, encryptedPassword string
	client := resty.New().SetRetryCount(3).SetTransport(captchaTransport(func(req *http.Request) (*http.Response, error) {
		status := http.StatusOK
		header := http.Header{"Content-Type": {"application/json"}}
		var body string
		switch req.URL.Path {
		case "/api/portal/unifyLoginForPC.action":
			portalRequests++
			status = http.StatusFound
			header.Set("Location", authPage)
		case "/api/logbox/separate/web/index.html":
			header.Set("Set-Cookie", "LOGIN_SESSION="+sessionCookie+"; Path=/")
			body = `<input type="hidden" name="captchaToken" value="fixture&#43;token">`
		case "/api/logbox/oauth2/appConf.do":
			fingerprint = req.Header.Get("user-finger")
			body = `{"result":0,"data":{"paramId":"fixture-param"}}`
		case "/api/logbox/config/encryptConf.do":
			body = fmt.Sprintf(`{"result":0,"data":{"pre":"{NRP}","pubKey":%q}}`, base64.StdEncoding.EncodeToString(publicKey))
		case "/api/logbox/oauth2/needcaptcha.do":
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			encryptedUser = req.Form.Get("userName")
			body = "0"
		case "/api/logbox/oauth2/loginSubmit.do", "/api/logbox/oauth2/picCaptcha.do",
			"/api/logbox/oauth2/sendSmsCodeForSecondAuth.do", "/api/logbox/oauth2/submitForSecondAuth.do":
			cookie, err := req.Cookie("LOGIN_SESSION")
			if err != nil || cookie.Value != sessionCookie || req.Header.Get("lt") != "fixture-lt" ||
				req.Header.Get("REQID") != "fixture-request" || req.Header.Get("Referer") != authPage ||
				fingerprint == "" || req.Header.Get("user-finger") != fingerprint {
				t.Fatalf("lost password login session on %s: headers = %v", req.URL.Path, req.Header)
			}
			if req.URL.Path == "/api/logbox/oauth2/picCaptcha.do" {
				if imageRequests >= len(images) || req.URL.Query().Get("token") != captchaToken || req.URL.Query().Get("REQID") != "fixture-request" {
					t.Fatalf("unexpected image request: %s", req.URL)
				}
				header.Set("Content-Type", "application/octet-stream")
				body = images[imageRequests]
				imageRequests++
				break
			}
			if err := req.ParseForm(); err != nil {
				t.Fatal(err)
			}
			if req.URL.Path == "/api/logbox/oauth2/sendSmsCodeForSecondAuth.do" {
				if req.Form.Get("mobile") != "fixture-mobile" {
					t.Fatal("SMS request did not use the provider's mobile identifier")
				}
				smsSends++
				body = `{"result":0}`
				break
			}
			if req.URL.Path == "/api/logbox/oauth2/submitForSecondAuth.do" {
				if req.Form.Get("mobile") != "fixture-mobile" || req.Form.Get("paramId") != "fixture-param" {
					t.Fatal("SMS verification did not reuse the password login parameters")
				}
				smsSubmits++
				body = fmt.Sprintf(`{"result":0,"toUrl":%q}`, redirectURL)
				break
			}
			if submits == 0 {
				encryptedPassword = req.Form.Get("password")
			}
			if req.Form.Get("captchaToken") != captchaToken || req.Form.Get("paramId") != "fixture-param" ||
				encryptedUser == "" || req.Form.Get("userName") != encryptedUser || encryptedPassword == "" ||
				req.Form.Get("password") != encryptedPassword {
				t.Fatal("password submission did not reuse the login parameters")
			}
			answers := []string{"", "wrong", "right"}
			if submits >= len(answers) || req.Form.Get("validateCode") != answers[submits] {
				t.Fatalf("unexpected password submission %d with answer %q", submits+1, req.Form.Get("validateCode"))
			}
			submits++
			if submits < len(answers) {
				body = `{"msg":"图形验证码错误，请重新输入"}`
			} else {
				body = `{"result":-133,"mobile":"fixture-mobile"}`
			}
		case "/getSessionForPC.action":
			if req.URL.Query().Get("redirectURL") != redirectURL {
				t.Errorf("unexpected session exchange redirect: %s", req.URL)
			}
			body = `{"res_code":0,"accessToken":"fixture-access","refreshToken":"fixture-refresh"}`
		default:
			return nil, fmt.Errorf("unexpected provider request: %s", req.URL)
		}
		return &http.Response{
			Request: req, StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)),
		}, nil
	}))

	d := &Cloud189PC{
		Storage:  model.Storage{Driver: config.Name, MountPath: "/captcha-fixture"},
		Addition: Addition{LoginType: "password", Username: "fixture-user", Password: "fixture-password", FamilyID: "fixture-family", NoUseOcr: true},
		client:   client,
	}
	if err := db.CreateStorage(&d.Storage); err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	t.Cleanup(func() { _ = d.Drop(ctx) })
	for _, step := range []struct {
		name, code, smsCode, wantError string
		image, submitCount, imageCount int
	}{
		{name: "first challenge", code: "stale-code", image: 0, submitCount: 1, imageCount: 1},
		{name: "save without a code", image: 0, submitCount: 1, imageCount: 1},
		{name: "rejected code issues a fresh image", code: "wrong", image: 1, submitCount: 2, imageCount: 2},
		{name: "answer fresh image", code: "right", wantError: "SMS code has been sent", image: -1, submitCount: 3, imageCount: 2},
		{name: "complete second device verification", smsCode: "123456", image: -1, submitCount: 3, imageCount: 2},
	} {
		if err := d.Drop(ctx); err != nil {
			t.Fatal(err)
		}
		d.VCode, d.SmsCode = step.code, step.smsCode
		// Reloading the original form must not change the generated fingerprint.
		d.UserFinger = ""
		err := d.Init(ctx)
		if step.image >= 0 {
			want := fmt.Sprintf(`need img validate code: <img src="data:image/png;base64,%s"/>`, base64.StdEncoding.EncodeToString([]byte(images[step.image])))
			if err == nil || err.Error() != want || d.Status != want {
				t.Fatalf("%s: got %v, want the current provider image", step.name, err)
			}
		} else if step.wantError != "" {
			if err == nil || !strings.Contains(err.Error(), step.wantError) {
				t.Fatalf("%s: got %v, want %q", step.name, err, step.wantError)
			}
		} else if err != nil {
			t.Fatalf("%s: %v", step.name, err)
		}
		if portalRequests != 1 || submits != step.submitCount || imageRequests != step.imageCount || d.VCode != "" {
			t.Fatalf("%s: got portal requests=%d, submissions=%d, image requests=%d, and code=%q", step.name, portalRequests, submits, imageRequests, d.VCode)
		}
	}
	persisted, err := db.GetStorageById(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	var addition Addition
	if err := json.Unmarshal([]byte(persisted.Addition), &addition); err != nil {
		t.Fatal(err)
	}
	if smsSends != 1 || smsSubmits != 1 {
		t.Fatalf("expected one SMS send and one verification, got %d and %d", smsSends, smsSubmits)
	}
	if d.loginParam != nil || addition.VCode != "" || addition.AccessToken != "fixture-access" || addition.RefreshToken != "fixture-refresh" {
		t.Fatal("completed login did not clear the challenge and persist the session tokens")
	}
}

func TestPasswordCaptchaImageErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body, want string
		status           int
	}{
		{name: "HTML", status: http.StatusOK, body: `<img src=x onerror="alert(1)">`, want: "valid PNG, JPEG, or GIF"},
		{name: "empty", status: http.StatusOK, want: "empty verification image"},
		{name: "HTTP failure", status: http.StatusForbidden, body: "forbidden", want: "HTTP 403"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := &Cloud189PC{
				Addition:   Addition{UserFinger: "fixture-finger"},
				loginParam: &LoginParam{},
				client: resty.New().SetTransport(captchaTransport(func(req *http.Request) (*http.Response, error) {
					return &http.Response{Request: req, StatusCode: tc.status, Header: http.Header{"Content-Type": {"image/png"}}, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				})),
			}
			err := d.requestPasswordCaptcha(context.Background(), false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !d.loginParam.captchaPending || d.loginParam.captchaPrompt != "" {
				t.Fatalf("got %v and prompt %q, want a recoverable image error containing %q", err, d.loginParam.captchaPrompt, tc.want)
			}
		})
	}
}

func TestPasswordCaptchaTokenAndIdentity(t *testing.T) {
	redirect := &url.URL{RawQuery: "lt=fixture-lt&reqId=fixture-req&captchaToken=fixture%2Btoken"}
	param, err := parseBaseParamFromRedirect(redirect)
	if err != nil || param.CaptchaToken != "fixture+token" {
		t.Fatalf("redirect did not supply the expected token: %v, %v", param, err)
	}

	for _, edit := range []func(*Cloud189PC){
		func(d *Cloud189PC) { d.Username = "changed-user" },
		func(d *Cloud189PC) { d.Password = "changed-password" },
		func(d *Cloud189PC) { d.UserFinger = "changed-fingerprint" },
		func(d *Cloud189PC) { d.LoginType = "qrcode" },
	} {
		d := &Cloud189PC{Addition: Addition{Username: "original-user", Password: "original-password", UserFinger: "original-fingerprint", VCode: "old-code"}}
		d.loginParam = &LoginParam{settings: d.passwordLoginSettings(), captchaPending: true}
		edit(d)
		d.discardChangedPasswordLogin()
		if d.loginParam != nil || d.VCode != "" {
			t.Fatal("identity edit retained the old image or answer")
		}
	}
}
