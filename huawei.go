package main

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"syscall"
	"time"
)

const (
	huaweiVerifyTitle = "新鲜记 · 设备确认"
	huaweiDailyTitle  = "新鲜记 · 到期提醒"
	huaweiLimit       = 64 << 10
)

type huawei struct {
	endpoint, category, keyID, issuer string
	key                               *rsa.PrivateKey
	client                            http.Client
}

func newHuawei(path, category string) (*huawei, error) {
	// Limit configuration to notification types relevant to this service.
	// https://developer.huawei.com/consumer/cn/doc/HarmonyOS-references/push-scenariozed-api-request-param/
	switch category {
	case "":
		category = "MARKETING"
	case "MARKETING", "WORK", "SUBSCRIPTION", "ACCOUNT", "DEVICE_REMINDER":
	default:
		return nil, errors.New("unsupported Huawei notification category")
	}
	bad := errors.New("invalid Huawei service account or project ID")
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("cannot open Huawei service account")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > huaweiLimit {
		return nil, bad
	}
	raw, err := io.ReadAll(io.LimitReader(f, huaweiLimit+1))
	var a struct {
		Project string `json:"project_id"`
		KeyID   string `json:"key_id"`
		Issuer  string `json:"sub_account"`
		Private string `json:"private_key"`
	}
	identifier := regexp.MustCompile(`^[!-~]{1,512}$`)
	if err != nil || len(raw) > huaweiLimit || json.Unmarshal(raw, &a) != nil ||
		!regexp.MustCompile(`^[0-9]{1,40}$`).MatchString(a.Project) ||
		!identifier.MatchString(a.KeyID) || !identifier.MatchString(a.Issuer) {
		return nil, bad
	}
	block, _ := pem.Decode([]byte(a.Private))
	if block == nil || block.Type != "PRIVATE KEY" {
		return nil, bad
	}
	parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	key, ok := parsed.(*rsa.PrivateKey)
	if err != nil || !ok || key.N.BitLen() < 2048 {
		return nil, bad
	}
	return &huawei{
		endpoint: "https://push-api.cloud.huawei.com/v3/" + a.Project + "/messages:send",
		category: category, keyID: a.KeyID, issuer: a.Issuer, key: key,
		client: http.Client{
			Timeout:       10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// https://developer.huawei.com/consumer/cn/doc/harmonyos-Guides/push-jwt-token/
func (h *huawei) jwt(now time.Time) (string, error) {
	header, _ := json.Marshal(map[string]string{"alg": "PS256", "typ": "JWT", "kid": h.keyID})
	claims, _ := json.Marshal(map[string]any{
		"iss": h.issuer, "aud": "https://oauth-login.cloud.huawei.com/oauth2/v3/token",
		"iat": now.Unix(), "exp": now.Add(15 * time.Minute).Unix(),
	})
	encode := base64.RawURLEncoding.EncodeToString
	unsigned := encode(header) + "." + encode(claims)
	hash := sha256.Sum256([]byte(unsigned))
	sig, err := rsa.SignPSS(rand.Reader, h.key, crypto.SHA256, hash[:],
		&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash})
	if err != nil {
		return "", err
	}
	return unsigned + "." + encode(sig), nil
}

// Avoid Huawei's default one-day offline cache for short-lived codes and tests.
func huaweiTTL(now time.Time, title string, test bool) int {
	if test || title != huaweiDailyTitle {
		return 300
	}
	local := now.In(time.FixedZone("Asia/Shanghai", 8*3600))
	midnight := time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, local.Location())
	return max(1, int(midnight.Sub(local)/time.Second))
}

func (h *huawei) Send(ctx context.Context, token, title, body string, test bool) string {
	now := time.Now()
	jwt, err := h.jwt(now)
	if err != nil {
		return "project_error"
	}
	payload, err := json.Marshal(map[string]any{
		"target": map[string][]string{"token": {token}},
		"payload": map[string]any{"notification": map[string]any{
			"title": title, "body": body, "category": h.category,
			"clickAction": map[string]int{"actionType": 0},
		}},
		"pushOptions": map[string]any{"testMessage": test, "ttl": huaweiTTL(now, title, test)},
	})
	if err != nil {
		return "failed"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, h.endpoint, bytes.NewReader(payload))
	if err != nil {
		return "failed"
	}
	req.Header.Set("Authorization", "Bearer "+jwt)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("push-type", "0")
	resp, err := h.client.Do(req)
	if err != nil {
		return "unknown"
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, huaweiLimit+1))
	if err != nil || len(raw) > huaweiLimit {
		return "unknown"
	}
	return huaweiResult(resp.StatusCode, raw, token)
}

// Provider error messages may echo device tokens. Return only local states.
// https://developer.huawei.com/consumer/cn/doc/harmonyos-references/push-scenariozed-api-response/
func huaweiResult(status int, raw []byte, token string) string {
	switch status {
	case 401, 403:
		return "project_error"
	case 200, 400:
		// Both can carry business error codes.
	case 404, 429:
		return "failed"
	default:
		return "unknown"
	}
	var ack struct{ Code, Msg string }
	if json.Unmarshal(raw, &ack) != nil {
		return "unknown"
	}
	switch ack.Code {
	case "80000000":
		if status == http.StatusOK {
			return "accepted"
		}
	case "80200001", "80200003", "80200005", "80300002", "80300036", "80300037":
		return "project_error"
	case "80100001", "80100003", "80100004", "80300008", "80300010", "80300029", "80300030":
		return "failed"
	case "80100000", "80300007":
		// "All tokens invalid" can also indicate a project or entitlement
		// problem. Disable only a device explicitly identified by the provider.
		var detail struct{ IllegalTokens map[string][]string }
		if json.Unmarshal([]byte(ack.Msg), &detail) == nil && len(detail.IllegalTokens) == 1 {
			for reason, tokens := range detail.IllegalTokens {
				if len(tokens) != 1 || tokens[0] != token {
					return "unknown"
				}
				switch reason {
				case "tokenFormatError", "tokenPlatformNotSupport":
					return "invalid_token"
				case "noRight", "noPushTypeRight", "appinfoError", "disableSendHuaweiMsgBecauseOfPenalty":
					return "project_error"
				default:
					return "failed"
				}
			}
		}
		if ack.Code == "80300007" {
			return "failed"
		}
	}
	return "unknown"
}
