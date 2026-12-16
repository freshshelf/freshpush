package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakePush struct {
	mu       sync.Mutex
	messages []string
	results  []string
	block    chan struct{}
	started  chan struct{}
}

func (f *fakePush) Send(_ context.Context, token, title, body string, test bool) string {
	f.mu.Lock()
	f.messages = append(f.messages, body)
	state := "accepted"
	if len(f.results) > 0 {
		state = f.results[0]
		f.results = f.results[1:]
	}
	f.mu.Unlock()
	if f.block != nil {
		f.started <- struct{}{}
		<-f.block
	}
	return state
}
func (f *fakePush) code() string {
	return regexp.MustCompile("确认码 ([0-9]{6})").FindStringSubmatch(f.messages[len(f.messages)-1])[1]
}

type suite struct {
	t            *testing.T
	s            *service
	path         string
	now          time.Time
	code, alerts *fakePush
}

const rootSecret = "test-only-admin"

func setup(t *testing.T) *suite {
	e := &suite{t: t, path: filepath.Join(t.TempDir(), "test.db"), now: time.Date(2026, 1, 1, 10, 0, 0, 0, shanghai), code: &fakePush{}, alerts: &fakePush{}}
	e.reopen()
	t.Cleanup(func() { e.s.db.Close() })
	return e
}
func (e *suite) reopen() {
	if e.s != nil {
		e.s.db.Close()
	}
	s, err := openStore(e.path, bytes.Repeat([]byte{3}, 32))
	if err != nil {
		e.t.Fatal(err)
	}
	s.now = func() time.Time { return e.now }
	s.verification = e.code
	s.reminder = e.alerts
	s.adminDigest = s.hash("admin", rootSecret)
	s.approved = true
	e.s = s
}

func call(h http.Handler, method, path, secret, key string, in any) *httptest.ResponseRecorder {
	b, _ := json.Marshal(in)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("Idempotency-Key", key)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	return w
}
func (e *suite) expect(w *httptest.ResponseRecorder, want int) object {
	e.t.Helper()
	if w.Code != want {
		e.t.Fatalf("expected HTTP %d, got %d %s", want, w.Code, w.Body)
	}
	var out object
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		e.t.Fatal(err)
	}
	return out
}
func (e *suite) admin(cmd object) object {
	e.t.Helper()
	return e.expect(call(e.s.admin(), "POST", "/admin/action", rootSecret, "", cmd), 200)
}
func (e *suite) api(path, secret, key string, body any, want int) object {
	e.t.Helper()
	method := "POST"
	if strings.HasPrefix(path, "status") {
		method = "GET"
	} else if strings.HasPrefix(path, "devices/") && len(path) == 40 {
		method = "DELETE"
	}
	return e.expect(call(e.s.public(), method, "/api/v1/"+path, secret, key, body), want)
}
func (e *suite) family() (string, string) {
	e.t.Helper()
	invite := e.admin(object{"action": "invite"})["inviteCode"]
	req := object{"inviteCode": invite, "protocolVersion": 1}
	response := e.api("register", "", "", req, 200)
	e.api("register", "", "", req, 403)
	return response["familyId"].(string), response["credential"].(string)
}
func (e *suite) begin(credential, token string) object {
	e.t.Helper()
	in := object{"id": randomID(16), "token": token, "consentVersion": 1}
	key := randomID(16)
	n := len(e.code.messages)
	out := e.api("devices/bind", credential, key, in, 200)
	e.api("devices/bind", credential, key, in, 200)
	if len(e.code.messages) != n+1 || out["code"] != nil || out["token"] != nil {
		e.t.Fatal("binding not private or not idempotent")
	}
	return object{"verificationId": out["verificationId"], "code": e.code.code(), "confirmTransfer": true}
}
func (e *suite) verify(credential string, confirmation object) target {
	e.t.Helper()
	out := e.api("devices/verify", credential, randomID(16), confirmation, 200)
	return target{out["id"].(string), int64(out["version"].(float64))}
}
func (e *suite) daily(id string, targets ...target) object {
	return object{"requestId": id, "businessDate": e.now.Format(time.DateOnly), "template": dailyTemplate, "devices": targets, "data": object{"days": 7, "expiringCount": 3, "expiredCount": 1, "includeOverdue": true}}
}

func TestHouseholdsAndTransfer(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	_, b := e.family()
	token := "first-test-token-private"
	first := e.verify(a, e.begin(a, token))
	second := e.verify(b, e.begin(b, "second-test-token"))
	key := randomID(16)
	e.api("push", a, key, e.daily(key, first, second), 403)
	if len(e.alerts.messages) != 0 {
		t.Fatal("sent mixed household batch")
	}
	e.api("devices/"+second.ID, a, randomID(16), object{"version": second.Version}, 200)
	if len(e.api("status", b, "", nil, 200)["devices"].([]any)) != 1 {
		t.Fatal("cross household deletion")
	}
	e.now = e.now.Add(61 * time.Second)
	transfer := e.begin(b, token)
	e.api("devices/verify", a, randomID(16), transfer, 404)
	if len(e.api("status", a, "", nil, 200)["devices"].([]any)) != 1 {
		t.Fatal("transfer before confirmation")
	}
	replacement := e.verify(b, transfer)
	e.api("push", a, key, e.daily(key, first), 403)
	e.api("push", b, key, e.daily(key, replacement), 200)
	e.api("status?requestId="+key, a, "", nil, 404)
	refresh := object{"id": second.ID, "version": second.Version, "token": "second-test-token"}
	e.api("devices/refresh", b, randomID(16), refresh, 200)
	refresh["token"] = "different-token"
	e.api("devices/refresh", b, randomID(16), refresh, 409)
	e.api("devices/refresh", b, randomID(16), refresh, 404)
	for range 2 {
		e.api("devices/"+replacement.ID, b, randomID(16), object{"version": replacement.Version}, 200)
	}
	if len(e.api("status", b, "", nil, 200)["devices"].([]any)) != 0 {
		t.Fatal("revocation failed")
	}
}
func TestVerificationRejectionAndUncertainDelivery(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	e.code.results = []string{"project_error", "unknown"}
	key := randomID(16)
	in := object{"id": randomID(16), "token": "rejected-test-token", "consentVersion": 1}
	for range 2 {
		e.api("devices/bind", a, key, in, 422)
	}
	var count int
	if err := e.s.db.QueryRow("SELECT count(*) FROM devices").Scan(&count); err != nil || count != 0 || len(e.code.messages) != 1 {
		t.Fatal("rejected challenge persisted or was resent")
	}
	e.verify(a, e.begin(a, "uncertain-test-token"))
}

func TestCodeAttemptLimitExpiryAndResend(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	token := "test-token-1234"
	req := e.begin(a, token)
	correct := req["code"]
	req["code"] = "000000"
	if correct == "000000" {
		req["code"] = "000001"
	}
	for range 5 {
		key := randomID(16)
		e.api("devices/verify", a, key, req, 400)
		e.api("devices/verify", a, key, req, 400)
	}
	req["code"] = correct
	e.api("devices/verify", a, randomID(16), req, 404)
	e.api("devices/bind", a, randomID(16), object{"id": randomID(16), "token": token, "consentVersion": 1}, 429)
	e.now = e.now.Add(time.Minute)
	old := e.begin(a, token)
	e.now = e.now.Add(time.Minute)
	fresh := e.begin(a, token)
	e.api("devices/verify", a, randomID(16), old, 404)
	e.now = e.now.Add(5 * time.Minute)
	e.api("devices/verify", a, randomID(16), fresh, 404)
	if err := e.s.cleanup(); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.s.db.QueryRow("SELECT count(*) FROM devices").Scan(&n); err != nil || n != 0 {
		t.Fatal("stale token not removed")
	}
}
func TestStrictTemplatesAndRecovery(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	first := e.verify(a, e.begin(a, "test-token-first"))
	second := e.verify(a, e.begin(a, "test-token-second"))
	key := randomID(16)
	req := e.daily(key, first, first, second)
	for _, field := range []string{"token", "title", "body", "url", "familyId"} {
		req[field] = "arbitrary"
		e.api("push", a, key, req, 400)
		delete(req, field)
	}
	e.alerts.results = []string{"accepted", "unknown"}
	out := e.api("push", a, key, req, 200)
	if out["accepted"] != float64(1) || out["unknown"] != float64(1) || out["status"] != "unknown" || !strings.Contains(e.alerts.messages[0], "已过期 1 批") {
		t.Fatal(out)
	}
	e.api("push", a, key, e.daily(key, first), 409)
	another := randomID(16)
	e.api("push", a, another, e.daily(another, first), 409)
	e.reopen()
	e.api("push", a, key, req, 200)
	if len(e.alerts.messages) != 2 {
		t.Fatal("redelivered after restart")
	}
	if _, err := e.s.db.Exec("UPDATE deliveries SET result='sending' WHERE device=?", first.ID); err != nil {
		t.Fatal(err)
	}
	e.reopen()
	if out = e.api("status?requestId="+key, a, "", nil, 200); out["unknown"] != float64(2) {
		t.Fatal(out)
	}
	e.now = e.now.Add(31 * 24 * time.Hour)
	if err := e.s.cleanup(); err != nil {
		t.Fatal(err)
	}
	e.api("status?requestId="+key, a, "", nil, 404)
	e.api("push", a, key, req, 400)
}
func TestConcurrentIdempotencyAndMidFlightRevocation(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	first := e.verify(a, e.begin(a, "first-token-concurrent"))
	second := e.verify(a, e.begin(a, "second-token-concurrent"))
	e.alerts.block = make(chan struct{})
	e.alerts.started = make(chan struct{}, 2)
	id := randomID(16)
	req := e.daily(id, first, second)
	res := make(chan *httptest.ResponseRecorder, 1)
	go func() { res <- call(e.s.public(), "POST", "/api/v1/push", a, id, req) }()
	select {
	case <-e.alerts.started:
	case <-time.After(3 * time.Second):
		t.Fatal("no send")
	}
	e.api("push", a, id, req, 202)
	e.api("status?requestId="+id, a, "", nil, 202)
	e.api("devices/"+second.ID, a, randomID(16), object{"version": second.Version}, 200)
	close(e.alerts.block)
	got := e.expect(<-res, 200)
	if got["status"] != "partial" || len(e.alerts.messages) != 1 {
		t.Fatal(got)
	}
}
func TestInviteCancellationAndQuotaFloor(t *testing.T) {
	e := setup(t)
	invite := e.admin(object{"action": "invite"})
	e.admin(object{"action": "cancel", "id": invite["inviteId"]})
	e.api("register", "", "", object{"inviteCode": invite["inviteCode"], "protocolVersion": 1}, 403)
	family, a := e.family()
	phone := e.verify(a, e.begin(a, "first-test-token"))
	confirmation := e.begin(a, "another-test-token")
	reduce := object{"action": "quota", "family": family, "quota": 1}
	e.expect(call(e.s.admin(), "POST", "/admin/action", rootSecret, "", reduce), 409)
	second := e.verify(a, confirmation)
	e.expect(call(e.s.admin(), "POST", "/admin/action", rootSecret, "", reduce), 409)
	id := randomID(16)
	e.api("push", a, id, e.daily(id, phone, second), 200)
}

func TestAdminSeparationQuotasAndNoSecretLeaks(t *testing.T) {
	e := setup(t)
	if w := call(e.s.public(), "GET", "/admin/overview", rootSecret, "", nil); w.Code != 404 {
		t.Fatal("public admin route")
	}
	e.expect(call(e.s.admin(), "GET", "/admin/overview", "", "", nil), 401)
	e.s.approved = false
	e.expect(call(e.s.admin(), "POST", "/admin/action", rootSecret, "", object{"action": "invite"}), 403)
	e.s.approved = true
	family, a := e.family()
	token := "sensitive-fake-huawei-token"
	dev := e.verify(a, e.begin(a, token))
	e.admin(object{"action": "quota", "family": family, "quota": 1})
	e.api("devices/bind", a, randomID(16), object{"id": randomID(16), "token": "another-token", "consentVersion": 1}, 429)
	for _, op := range []string{"suspend", "resume"} {
		e.admin(object{"action": op, "family": family})
		status := 200
		if op == "suspend" {
			status = 403
		}
		e.api("status", a, "", nil, status)
	}
	rotated := e.admin(object{"action": "rotate", "family": family})["credential"].(string)
	e.api("status", a, "", nil, 401)
	e.api("status", rotated, "", nil, 200)
	overview := call(e.s.admin(), "GET", "/admin/overview", rootSecret, "", nil)
	e.expect(overview, 200)
	raw, err := os.ReadFile(e.path)
	if err != nil {
		t.Fatal(err)
	}
	for _, sensitive := range []string{a, rotated, token, rootSecret} {
		if strings.Contains(overview.Body.String(), sensitive) || bytes.Contains(raw, []byte(sensitive)) {
			t.Fatal("exposed secret")
		}
	}
	e.admin(object{"action": "revoke", "family": family, "id": dev.ID, "version": dev.Version})
	if _, err := openStore(e.path, make([]byte, 32)); err == nil {
		t.Fatal("accepted wrong encryption key")
	}
}
func TestTestTemplateLimitsAndInvalidToken(t *testing.T) {
	e := setup(t)
	_, a := e.family()
	phone := e.verify(a, e.begin(a, "test-token-manual"))
	for i, expected := range []int{200, 429, 200, 200, 429} {
		key := fmt.Sprintf("test-key-%d", i)
		req := e.daily(key, phone)
		req["template"] = testTemplate
		req["data"] = object{}
		e.api("push", a, key, req, expected)
		if i > 0 {
			e.now = e.now.Add(15 * time.Second)
		}
	}
	e.alerts.results = []string{"invalid_token"}
	key := randomID(16)
	e.api("push", a, key, e.daily(key, phone), 200)
	if len(e.api("status", a, "", nil, 200)["devices"].([]any)) != 0 {
		t.Fatal("invalid token still active")
	}
}
