package main

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func huaweiFixture(t *testing.T) (string, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]string{
		"project_id": "123456789", "key_id": "mock-key", "sub_account": "mock-account",
		"private_key": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})),
		"token_uri":   "https://ignore.invalid",
	})
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "service.json")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		t.Fatal(err)
	}
	return file, &key.PublicKey
}

func TestHuaweiCredentials(t *testing.T) {
	file, _ := huaweiFixture(t)
	h, err := newHuawei(file, "")
	if err != nil || h.category != "MARKETING" {
		t.Fatal("missing default category")
	}
	for _, category := range []string{"MARKETING", "ACCOUNT", "WORK", "DEVICE_REMINDER", "SUBSCRIPTION"} {
		if h, err := newHuawei(file, category); err != nil || h.category != category {
			t.Fatalf("unexpected category error for %s", category)
		}
	}
	for _, category := range []string{"UNKNOWN", "work", "WORK ", "PLAY_VOICE"} {
		if _, err := newHuawei(file, category); err == nil {
			t.Fatalf("unsupported category accepted: %s", category)
		}
	}
	original, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		strings.Replace(string(original), "123456789", "../bad", 1),
		strings.Replace(string(original), "mock-key", "", 1),
		strings.Replace(string(original), "mock-account", "", 1),
		strings.Replace(string(original), "BEGIN PRIVATE KEY", "BEGIN INVALID", 1),
		string(original) + strings.Repeat(" ", huaweiLimit),
	} {
		if err = os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := newHuawei(file, ""); err == nil || strings.Contains(err.Error(), "mock-") {
			t.Fatal("bad credentials accepted or raw details returned")
		}
	}
}

func checkHuaweiJWT(t *testing.T, auth string, public *rsa.PublicKey) {
	t.Helper()
	parts := strings.Split(strings.TrimPrefix(auth, "Bearer "), ".")
	if !strings.HasPrefix(auth, "Bearer ") || len(parts) != 3 {
		t.Fatal("invalid Authorization header")
	}
	decode := func(s string) []byte {
		b, err := base64.RawURLEncoding.DecodeString(s)
		if err != nil {
			t.Fatal("invalid JWT encoding")
		}
		return b
	}
	var header struct{ Alg, Kid, Typ string }
	var claims struct {
		Aud, Iss string
		Exp, Iat int64
	}
	if json.Unmarshal(decode(parts[0]), &header) != nil ||
		header.Alg != "PS256" || header.Kid != "mock-key" || header.Typ != "JWT" {
		t.Fatal("invalid JWT header")
	}
	if json.Unmarshal(decode(parts[1]), &claims) != nil || claims.Iss != "mock-account" ||
		claims.Aud != "https://oauth-login.cloud.huawei.com/oauth2/v3/token" ||
		claims.Exp-claims.Iat != 900 || claims.Iat > time.Now().Unix() || claims.Exp <= time.Now().Unix() {
		t.Fatal("invalid JWT claims")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if rsa.VerifyPSS(public, crypto.SHA256, digest[:], decode(parts[2]),
		&rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash}) != nil {
		t.Fatal("invalid JWT signature")
	}
}

type huaweiTransport func(*http.Request) (*http.Response, error)

func (f huaweiTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	defer r.Body.Close()
	return f(r)
}

func TestHuaweiSubmission(t *testing.T) {
	path, public := huaweiFixture(t)
	h, err := newHuawei(path, "WORK")
	if err != nil {
		t.Fatal(err)
	}
	for _, test := range []bool{true, false} {
		h.client.Transport = huaweiTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method != "POST" || r.URL.String() != "https://push-api.cloud.huawei.com/v3/123456789/messages:send" ||
				r.Header.Get("Content-Type") != "application/json" || r.Header.Get("push-type") != "0" {
				t.Fatal("incorrect Huawei endpoint or headers")
			}
			checkHuaweiJWT(t, r.Header.Get("Authorization"), public)
			var data struct {
				Target  struct{ Token []string }
				Payload struct {
					Notification struct {
						Category, Title, Body string
						ClickAction           struct{ ActionType *int }
					}
				}
				PushOptions struct {
					TestMessage bool
					TTL         int
				}
			}
			if json.NewDecoder(r.Body).Decode(&data) != nil {
				t.Fatal("invalid push JSON")
			}
			n := data.Payload.Notification
			if len(data.Target.Token) != 1 || data.Target.Token[0] != "mock-device" ||
				n.Category != "WORK" || n.Title != huaweiDailyTitle || n.Body != "到期 1 批" ||
				n.ClickAction.ActionType == nil || *n.ClickAction.ActionType != 0 ||
				data.PushOptions.TestMessage != test || data.PushOptions.TTL < 1 {
				t.Fatal("invalid notification")
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"code":"80000000"}`))}, nil
		})
		if got := h.Send(context.Background(), "mock-device", huaweiDailyTitle, "到期 1 批", test); got != "accepted" {
			t.Fatalf("unexpected outcome %s", got)
		}
	}
	calls := 0
	h.client.Transport = huaweiTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls != 1 {
			t.Fatal("followed provider redirect")
		}
		return &http.Response{StatusCode: 307, Header: http.Header{"Location": {"https://other.invalid"}},
			Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if got := h.Send(context.Background(), "mock-device", huaweiVerifyTitle, "测试", false); got != "unknown" || calls != 1 {
		t.Fatal("unexpected redirect handling")
	}
	h.client.Transport = huaweiTransport(func(*http.Request) (*http.Response, error) {
		return nil, context.DeadlineExceeded
	})
	if got := h.Send(context.Background(), "mock-device", huaweiVerifyTitle, "测试", false); got != "unknown" {
		t.Fatal("timeout treated as a definitive outcome")
	}
}

func TestHuaweiOfflineTTL(t *testing.T) {
	at := time.Date(2026, 12, 31, 15, 59, 0, 0, time.UTC)
	if huaweiTTL(at, huaweiDailyTitle, false) != 60 || huaweiTTL(at, huaweiVerifyTitle, false) != 300 ||
		huaweiTTL(at, huaweiDailyTitle, true) != 300 {
		t.Fatal("stale notification TTL")
	}
}

func TestHuaweiResults(t *testing.T) {
	for _, tc := range []struct {
		status    int
		raw, want string
	}{
		{200, `{"code":"80000000"}`, "accepted"},
		{400, `{"code":"80000000"}`, "unknown"},
		{502, `{"code":"80000000"}`, "unknown"},
		{401, "", "project_error"},
		{200, `{"code":"80200005"}`, "project_error"},
		{400, `{"code":"80300002"}`, "project_error"},
		{200, `{"code":"80300007","msg":"{\"illegalTokens\":{\"noRight\":[\"device-1\"]}}"}`, "project_error"},
		{400, `{"code":"80300007","msg":"{\"illegalTokens\":{\"tokenFormatError\":[\"device-1\"]}}"}`, "invalid_token"},
		{200, `{"code":"80100000","msg":"{\"illegalTokens\":{\"tokenPlatformNotSupport\":[\"device-1\"]}}"}`, "invalid_token"},
		{200, `{"code":"80100000","msg":"{\"illegalTokens\":{\"tokenFormatError\":[\"device-2\"]}}"}`, "unknown"},
		{200, `{"code":"80100000"}`, "unknown"},
		{200, `{"code":"80300007"}`, "failed"},
		{200, `{"code":"80300029"}`, "failed"},
		{400, `{"code":"80100003","msg":"device-1"}`, "failed"},
		{200, `{"code":80000000}`, "unknown"},
		{200, `{"code":"81000001"}`, "unknown"},
		{200, `{"msg":"device-1"}`, "unknown"},
		{200, "unexpected", "unknown"},
	} {
		if got := huaweiResult(tc.status, []byte(tc.raw), "device-1"); got != tc.want {
			t.Errorf("response %d %s = %s, want %s", tc.status, tc.raw, got, tc.want)
		}
	}
}
