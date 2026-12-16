package main

import (
	"bytes"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"
)

var (
	shanghai     = time.FixedZone("Asia/Shanghai", 8*3600)
	keyFormat    = regexp.MustCompile("^[a-zA-Z0-9_-]{8,96}$")
	deviceFormat = regexp.MustCompile("^[a-f0-9]{32}$")
	tokenFormat  = regexp.MustCompile("^[!-~]{8,}$")
	digits       = regexp.MustCompile("^[0-9]{6}$")
)

type object = map[string]any
type problem struct {
	code    int
	message string
}

func (p *problem) Error() string { return p.message }
func bad(message string) error   { return &problem{400, message} }

var (
	unauthorized = &problem{401, "接入凭证无效"}
	forbidden    = &problem{403, "该操作未获授权"}
	conflict     = &problem{409, "请求冲突，请核对接入或设备状态"}
	notFound     = &problem{404, "未找到记录"}
	limited      = &problem{429, "请求过于频繁，请稍后重试"}
)

func respond(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(v)
}
func reject(w http.ResponseWriter, err error) {
	var p *problem
	if !errors.As(err, &p) {
		p = &problem{503, "服务暂不可用"}
	}
	if p.code == 429 {
		w.Header().Set("Retry-After", "60")
	}
	respond(w, p.code, object{"error": p.message})
}
func decode(b []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if !bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) || dec.Decode(v) != nil || dec.Decode(new(any)) != io.EOF {
		return bad("请检查请求字段")
	}
	return nil
}
func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if !strings.HasPrefix(h, "Bearer ") || len(h) > 200 {
		return ""
	}
	return strings.TrimPrefix(h, "Bearer ")
}
func source(r *http.Request) string {
	// Public API listener is loopback-only on the host. Nginx overwrites
	// X-Real-IP, never appends the header supplied by a client.
	if ip := net.ParseIP(r.Header.Get("X-Real-IP")); ip != nil {
		return ip.String()
	}
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	return host
}
func (s *service) public() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if err := s.db.PingContext(r.Context()); err != nil {
			reject(w, err)
			return
		}
		respond(w, 200, object{"ok": true, "approved": s.approved})
	})
	for _, op := range []string{"POST /api/v1/register", "POST /api/v1/devices/bind", "POST /api/v1/devices/verify", "POST /api/v1/devices/refresh", "DELETE /api/v1/devices/{id}", "POST /api/v1/push", "GET /api/v1/status"} {
		mux.HandleFunc(op, s.api)
	}
	return mux
}

type action struct {
	*service
	tx                  *sql.Tx
	body                []byte
	family, key, source string
	now                 time.Time
	quota               int
	after               func() error // External work performed only after a successful commit.
}

func (a *action) limit(scope string, seconds, max int) error {
	var n int
	err := a.tx.QueryRow("SELECT count(*) FROM limits WHERE bucket=? AND created>?", scope, a.now.Unix()-int64(seconds)).Scan(&n)
	if err != nil {
		return err
	}
	if n >= max {
		return limited
	}
	_, err = a.tx.Exec("INSERT INTO limits VALUES(?,?)", scope, a.now.Unix())
	return err
}
func (a *action) authenticate(credential string) error {
	var enabled bool
	err := a.tx.QueryRow("SELECT id,quota,enabled FROM families WHERE digest=?", a.hash("credential", credential)).Scan(&a.family, &a.quota, &enabled)
	if err == sql.ErrNoRows {
		return unauthorized
	}
	if err != nil {
		return err
	}
	if !enabled {
		return forbidden
	}
	return nil
}
func (s *service) api(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 16<<10))
	if err != nil {
		reject(w, bad("请求过大"))
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		reject(w, err)
		return
	}
	defer tx.Rollback()
	a := &action{service: s, tx: tx, body: body, key: r.Header.Get("Idempotency-Key"), source: s.hash("ip", source(r)), now: s.now().In(shanghai)}
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/")
	if path == "register" {
		out, err := a.register()
		if err == nil {
			err = tx.Commit()
		}
		if err != nil {
			reject(w, err)
			return
		}
		respond(w, 200, out)
		return
	}
	if err = a.authenticate(bearer(r)); err != nil {
		reject(w, err)
		return
	}
	if path == "status" {
		if id := r.URL.Query().Get("requestId"); id != "" {
			tx.Rollback()
			s.show(w, a.family, id)
			return
		}
		v, err := a.status()
		if err != nil {
			reject(w, err)
			return
		}
		respond(w, 200, v)
		return
	}
	if !keyFormat.MatchString(a.key) {
		reject(w, bad("缺少有效的 Idempotency-Key"))
		return
	}
	signature := s.hash("write", path+"\x00"+string(body))
	var prior string
	var code int
	var result json.RawMessage
	err = tx.QueryRow("SELECT signature,code,result FROM operations WHERE family=? AND key=?", a.family, a.key).Scan(&prior, &code, &result)
	if err == nil {
		tx.Rollback()
		if subtle.ConstantTimeCompare([]byte(prior), []byte(signature)) != 1 {
			reject(w, conflict)
			return
		}
		if path == "push" {
			s.show(w, a.family, a.key)
			return
		}
		respond(w, code, result)
		return
	}
	if err != sql.ErrNoRows {
		reject(w, err)
		return
	}
	var out any
	switch path {
	case "devices/bind":
		out, err = a.bind()
	case "devices/verify":
		out, err = a.verify()
	case "devices/refresh":
		out, err = a.refresh()
	case "push":
		out, err = a.push()
	default:
		out, err = a.remove(r.PathValue("id"))
	}
	code = 200
	if err != nil {
		// Wrong codes consume an attempt; a changed token invalidates the old
		// binding. Other errors must roll back both the mutation and rate charge.
		if (path == "devices/verify" && errors.Is(err, wrongCode)) || (path == "devices/refresh" && errors.Is(err, changedToken)) {
			code = err.(*problem).code
			out = object{"error": err.Error()}
		} else {
			reject(w, err)
			return
		}
	}
	result, err = json.Marshal(out)
	if err == nil {
		_, err = tx.Exec("INSERT INTO operations VALUES(?,?,?,?,?,?)", a.family, a.key, signature, a.now.Unix(), code, []byte(result))
	}
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		reject(w, err)
		return
	}
	if a.after != nil {
		if err := a.after(); err != nil {
			reject(w, err)
			return
		}
	}
	if path == "push" {
		s.show(w, a.family, a.key)
		return
	}
	respond(w, code, result)
}

func (a *action) register() (any, error) {
	var in struct {
		InviteCode      string
		ProtocolVersion int
	}
	if err := decode(a.body, &in); err != nil || in.ProtocolVersion != 1 || !keyFormat.MatchString(in.InviteCode) {
		return nil, bad("请检查邀请码和协议版本")
	}
	if !a.approved {
		return nil, forbidden
	}
	res, err := a.tx.Exec("DELETE FROM invites WHERE digest=? AND expires>?", a.hash("invite", in.InviteCode), a.now.Unix())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, forbidden
	}
	id, credential := "F-"+randomID(6), randomID(32)
	if _, err = a.tx.Exec("INSERT INTO families(id,digest) VALUES(?,?)", id, a.hash("credential", credential)); err != nil {
		return nil, err
	}
	_, err = a.tx.Exec("INSERT INTO audit VALUES(?,?,?,?)", a.now.Unix(), "register", id, "")
	return object{"familyId": id, "credential": credential}, err
}

type target struct {
	ID      string `json:"id"`
	Version int64  `json:"version"`
}

func (a *action) status() (any, error) {
	rows, err := a.tx.Query("SELECT id,version FROM devices WHERE family=? AND verified>0 ORDER BY id", a.family)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	devices := []target{}
	for rows.Next() {
		var t target
		if err = rows.Scan(&t.ID, &t.Version); err != nil {
			return nil, err
		}
		devices = append(devices, t)
	}
	return object{"familyId": a.family, "devices": devices, "approved": a.approved}, rows.Err()
}
