package bridge

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"net/url"
	"strings"

	"github.com/makiuchi-d/gozxing"
	"github.com/makiuchi-d/gozxing/qrcode"
)

// PairingInfo holds a parsed Hub URL and optional auth token for auto-pairing.
type PairingInfo struct {
	HubURL    string `json:"hub_url"`
	AuthToken string `json:"auth_token"`
	Raw       string `json:"raw"`
}

// ParsePairingPayload parses decisionhub://pair URI, HTTP(S) pairing URL, or
// JSON pairing payload into a validated PairingInfo.
func ParsePairingPayload(raw string) (PairingInfo, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return PairingInfo{}, errors.New("配对内容为空")
	}

	var hubURL, token string
	if strings.HasPrefix(s, "{") {
		var m map[string]any
		if err := json.Unmarshal([]byte(s), &m); err != nil {
			return PairingInfo{}, fmt.Errorf("配对 JSON 格式无效: %w", err)
		}
		hubURL = firstString(m, "hub_url", "url", "hubUrl")
		token = firstString(m, "auth_token", "token", "authToken")
	} else if u, err := url.Parse(s); err == nil {
		switch strings.ToLower(u.Scheme) {
		case "decisionhub":
			if strings.ToLower(u.Host) != "pair" && strings.Trim(u.Path, "/") != "pair" {
				return PairingInfo{}, errors.New("不支持的配对 URI")
			}
			q := u.Query()
			hubURL = strings.TrimSpace(q.Get("url"))
			if hubURL == "" {
				hubURL = strings.TrimSpace(q.Get("hub_url"))
			}
			token = strings.TrimSpace(q.Get("token"))
			if token == "" {
				token = strings.TrimSpace(q.Get("auth_token"))
			}
		case "http", "https":
			q := u.Query()
			token = strings.TrimSpace(q.Get("token"))
			if token == "" {
				token = strings.TrimSpace(q.Get("auth_token"))
			}
			q.Del("token")
			q.Del("auth_token")
			u.RawQuery = q.Encode()
			hubURL = u.String()
		default:
			return PairingInfo{}, errors.New("不支持的配对格式，请扫描 Decision Hub 二维码")
		}
	} else {
		return PairingInfo{}, errors.New("无法解析配对内容")
	}

	hubURL = strings.TrimRight(strings.TrimSpace(hubURL), "/")
	parsed, err := url.Parse(hubURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || strings.TrimSpace(parsed.Host) == "" {
		return PairingInfo{}, errors.New("配对内容缺少有效的 http/https Hub 地址")
	}
	return PairingInfo{
		HubURL:    hubURL,
		AuthToken: strings.TrimSpace(token),
		Raw:       s,
	}, nil
}

func firstString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// DecodePairingQR decodes a QR code from JPEG/PNG bytes and parses it as
// PairingInfo. If the image contains no readable QR code yet, found is false
// and err is nil so camera frame polling can continue seamlessly.
func DecodePairingQR(imgBytes []byte) (PairingInfo, bool, error) {
	if len(imgBytes) == 0 {
		return PairingInfo{}, false, errors.New("图片数据为空")
	}
	img, _, err := image.Decode(bytes.NewReader(imgBytes))
	if err != nil {
		return PairingInfo{}, false, fmt.Errorf("无法解析图片: %w", err)
	}
	bmp, err := gozxing.NewBinaryBitmapFromImage(img)
	if err != nil {
		if isNoQRFoundErr(err) {
			return PairingInfo{}, false, nil
		}
		return PairingInfo{}, false, err
	}
	hints := map[gozxing.DecodeHintType]any{
		gozxing.DecodeHintType_TRY_HARDER: true,
	}
	res, err := qrcode.NewQRCodeReader().Decode(bmp, hints)
	if err != nil {
		if isNoQRFoundErr(err) {
			return PairingInfo{}, false, nil
		}
		return PairingInfo{}, false, err
	}
	info, err := ParsePairingPayload(res.GetText())
	return info, true, err
}

func isNoQRFoundErr(err error) bool {
	if err == nil {
		return false
	}
	switch err.(type) {
	case gozxing.NotFoundException, gozxing.ChecksumException, gozxing.FormatException, gozxing.ReaderException:
		return true
	}
	return false
}
