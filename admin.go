package main

import (
	"crypto/subtle"
	"database/sql"
	"embed"
	"io"
	"net/http"
	"time"
)

//go:embed admin.html admin.js admin.css
var assets embed.FS

func (s *service) admin() http.Handler {
	mux := http.NewServeMux()
	for path, file := range map[string]string{"/{$}": "admin.html", "/admin.css": "admin.css", "/admin.js": "admin.js"} {
		mux.HandleFunc("GET "+path, func(w http.ResponseWriter, r *http.Request) { http.ServeFileFS(w, r, assets, file) })
	}
	mux.HandleFunc("GET /admin/overview", s.manage)
	mux.HandleFunc("POST /admin/action", s.manage)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		mux.ServeHTTP(w, r)
	})
}

func (s *service) manage(w http.ResponseWriter, r *http.Request) {
	if s.adminDigest == "" || subtle.ConstantTimeCompare([]byte(s.hash("admin", bearer(r))), []byte(s.adminDigest)) != 1 {
		reject(w, unauthorized)
		return
	}
	if r.Method == "GET" {
		result, err := s.overview(r.URL.Query().Get("requestId"))
		if err != nil {
			reject(w, err)
			return
		}
		respond(w, 200, result)
		return
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	var in command
	if err != nil || decode(raw, &in) != nil {
		reject(w, bad("请检查管理操作"))
		return
	}
	tx, err := s.db.Begin()
	if err != nil {
		reject(w, err)
		return
	}
	defer tx.Rollback()
	out, err := s.apply(tx, in)
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		reject(w, err)
		return
	}
	respond(w, 200, out)
}

type command struct {
	Action, Family, ID string
	Quota              int
	Version            int64
}

func (s *service) apply(tx *sql.Tx, in command) (any, error) {
	now := s.now()
	out := object{"ok": true}
	var res sql.Result
	var err error
	switch in.Action {
	case "invite":
		if !s.approved {
			return nil, forbidden
		}
		code := randomID(24)
		in.ID = randomID(8)
		res, err = tx.Exec("INSERT INTO invites VALUES(?,?,?)", in.ID, s.hash("invite", code), now.Add(24*time.Hour).Unix())
		out["inviteCode"] = code
		out["inviteId"] = in.ID
	case "cancel":
		res, err = tx.Exec("DELETE FROM invites WHERE id=?", in.ID)
	case "suspend", "resume":
		res, err = tx.Exec("UPDATE families SET enabled=? WHERE id=?", in.Action == "resume", in.Family)
	case "rotate":
		secret := randomID(32)
		res, err = tx.Exec("UPDATE families SET digest=? WHERE id=?", s.hash("credential", secret), in.Family)
		out["credential"] = secret
	case "quota":
		if in.Quota < 1 || in.Quota > 10 {
			return nil, bad("配额应为 1 到 10 台")
		}
		var used int
		if err = tx.QueryRow("SELECT count(*) FROM devices WHERE family=? AND (verified>0 OR expires>?)", in.Family, now.Unix()).Scan(&used); err != nil {
			return nil, err
		}
		if in.Quota < used {
			return nil, &problem{409, "配额低于已验证和待确认设备总数，请先在家庭 NAS 撤销多余设备的授权并核对云端状态"}
		}
		res, err = tx.Exec("UPDATE families SET quota=? WHERE id=?", in.Quota, in.Family)
	case "revoke":
		res, err = tx.Exec("DELETE FROM devices WHERE family=? AND id=? AND version=?", in.Family, in.ID, in.Version)
	default:
		return nil, bad("未知操作")
	}
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, notFound
	}
	_, err = tx.Exec("INSERT INTO audit VALUES(?,?,?,?)", now.Unix(), in.Action, in.Family, in.ID)
	return out, err
}

// Whitelist every field returned to the maintainer. Raw tokens, proofs,
// credentials, fingerprints and notification content never enter this query.
func (s *service) overview(requestID string) (object, error) {
	out := object{"approved": s.approved}
	queries := []struct {
		name, sql string
		args      []any
	}{
		{"families", "SELECT id,enabled,quota FROM families ORDER BY id", nil},
		{"devices", "SELECT family,id,version,verified,created FROM devices ORDER BY created DESC", nil},
		{"invites", "SELECT id,expires FROM invites WHERE expires>? ORDER BY expires DESC", []any{s.now().Unix()}},
		{"deliveries", `SELECT d.family,d.request,d.device,d.result,r.created,r.kind FROM deliveries d
    JOIN requests r ON d.family=r.family AND d.request=r.id WHERE ?='' OR d.request=? ORDER BY r.created DESC LIMIT 100`, []any{requestID, requestID}},
		{"audit", "SELECT at,action,family,target FROM audit ORDER BY rowid DESC LIMIT 50", nil},
		{"totals", "SELECT result,count(*) AS total FROM deliveries GROUP BY result", nil},
	}
	for _, q := range queries {
		rows, err := s.db.Query(q.sql, q.args...)
		if err != nil {
			return nil, err
		}
		items, err := readRows(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		out[q.name] = items
	}
	return out, nil
}
func readRows(rows *sql.Rows) ([]object, error) {
	keys, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	results := []object{}
	for rows.Next() {
		vals := make([]any, len(keys))
		for i := range vals {
			vals[i] = new(any)
		}
		if err = rows.Scan(vals...); err != nil {
			return nil, err
		}
		row := object{}
		for i, key := range keys {
			row[key] = *vals[i].(*any)
		}
		results = append(results, row)
	}
	return results, rows.Err()
}
