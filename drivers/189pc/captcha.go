package _189pc

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/drivers/base"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	jsoniter "github.com/json-iterator/go"
)

type passwordLoginSettings struct {
	username, password        string
	deviceID, userFinger      string
	clientSn, jgOpenID        string
	accessToken, refreshToken string
}

func (y *Cloud189PC) passwordLoginSettings() passwordLoginSettings {
	return passwordLoginSettings{
		username: y.Username, password: y.Password,
		deviceID: y.DeviceID, userFinger: y.UserFinger,
		clientSn: y.ClientSn, jgOpenID: y.JgOpenId,
		accessToken: y.AccessToken, refreshToken: y.RefreshToken,
	}
}

func (y *Cloud189PC) discardChangedPasswordLogin() {
	if y.loginParam == nil {
		return
	}
	settings := y.passwordLoginSettings()
	// Save can replay the original form, before the fingerprint was generated.
	if settings.userFinger == "" {
		settings.userFinger = y.loginParam.settings.userFinger
	}
	if y.ref != nil || y.LoginType == "qrcode" || settings != y.loginParam.settings {
		y.loginParam = nil
		y.VCode = ""
		return
	}
	y.UserFinger = settings.userFinger
}

func (y *Cloud189PC) requestPasswordCaptcha(ctx context.Context, allowOCR bool) error {
	param := y.loginParam
	param.captchaPending = true
	param.captchaPrompt = ""
	y.VCode = ""

	body, format, err := y.fetchPasswordCaptcha(ctx, param)
	if err != nil {
		return err
	}
	// Only the existing precheck path may use configured OCR.
	if allowOCR && !y.NoUseOcr {
		if ocrURL := setting.GetStr(conf.OcrApi); ocrURL != "" {
			res, err := base.RestyClient.R().SetContext(ctx).
				SetMultipartField("image", "validateCode.png", "image/png", bytes.NewReader(body)).
				Post(ocrURL)
			if err != nil {
				return err
			}
			if jsoniter.Get(res.Body(), "status").ToInt() == 200 {
				if code := strings.TrimSpace(jsoniter.Get(res.Body(), "result").ToString()); code != "" {
					y.VCode = code
					param.captchaPending = false
					return nil
				}
			}
		}
	}

	param.captchaPrompt = fmt.Sprintf(`need img validate code: <img src="data:image/%s;base64,%s"/>`, format, base64.StdEncoding.EncodeToString(body))
	return errors.New(param.captchaPrompt)
}

func (y *Cloud189PC) fetchPasswordCaptcha(ctx context.Context, param *LoginParam) ([]byte, string, error) {
	res, err := y.client.R().SetContext(ctx).
		SetHeaders(y.loginHeaders(param.BaseLoginParam)).
		SetHeader("Accept", "image/png,image/jpeg,image/gif").
		SetQueryParams(map[string]string{
			"token": param.CaptchaToken,
			"REQID": param.ReqId,
			"rnd":   fmt.Sprint(timestamp()),
		}).SetDoNotParseResponse(true).
		Get(AUTH_URL + "/api/logbox/oauth2/picCaptcha.do")
	if err != nil {
		if ctx.Err() != nil {
			return nil, "", ctx.Err()
		}
		return nil, "", errors.New("could not fetch the 189 Cloud verification image")
	}
	defer res.RawBody().Close()
	if !res.IsSuccess() {
		return nil, "", fmt.Errorf("could not fetch the 189 Cloud verification image (HTTP %d)", res.StatusCode())
	}

	const maxImageBytes = 1 << 20
	body, err := io.ReadAll(io.LimitReader(res.RawBody(), maxImageBytes+1))
	if err != nil {
		return nil, "", fmt.Errorf("could not read the 189 Cloud verification image: %w", err)
	}
	if len(body) == 0 {
		return nil, "", errors.New("189 Cloud returned an empty verification image")
	}
	if len(body) > maxImageBytes {
		return nil, "", errors.New("189 Cloud verification image is too large")
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(body))
	if err != nil || (format != "png" && format != "jpeg" && format != "gif") {
		return nil, "", errors.New("189 Cloud did not return a valid PNG, JPEG, or GIF verification image")
	}
	if config.Width > 2048 || config.Height > 2048 {
		return nil, "", errors.New("189 Cloud verification image is too large")
	}
	if _, _, err = image.Decode(bytes.NewReader(body)); err != nil {
		return nil, "", errors.New("189 Cloud returned a damaged verification image")
	}
	return body, format, nil
}
