package main

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"net/http"
	"time"
)

const (
	dailyTemplate = "expiry_reminder"
	testTemplate  = "test_notification"
)

type pushRequest struct {
	RequestID, BusinessDate, Template string
	Devices                           []target
	Data                              struct {
		Days, ExpiringCount, ExpiredCount int
		IncludeOverdue                    bool
	}
}

func (p pushRequest) render() (string, string, error) {
	d := p.Data
	if p.Template == testTemplate && len(p.Devices) == 1 && d.Days == 0 && d.ExpiringCount == 0 && d.ExpiredCount == 0 && !d.IncludeOverdue {
		return "新鲜记 · 测试通知", "这是统一推送测试消息。收到后请在新鲜记中确认。", nil
	}
	if p.Template != dailyTemplate || d.Days < 0 || d.Days > 90 || d.ExpiringCount < 0 || d.ExpiredCount < 0 || (d.ExpiringCount == 0 && d.ExpiredCount == 0) || (!d.IncludeOverdue && d.ExpiredCount != 0) {
		return "", "", bad("请检查模板和到期数量")
	}
	text := fmt.Sprintf("今天到期 %d 批", d.ExpiringCount)
	if d.Days > 0 {
		text = fmt.Sprintf("未来 %d 天内到期 %d 批（含今天）", d.Days, d.ExpiringCount)
	}
	if d.IncludeOverdue {
		text += fmt.Sprintf("，已过期 %d 批", d.ExpiredCount)
	}
	return huaweiDailyTitle, text + "。请打开新鲜记查看清单。", nil
}

func (a *action) push() (any, error) {
	if !a.approved {
		return nil, forbidden
	}
	var p pushRequest
	if err := decode(a.body, &p); err != nil || p.RequestID != a.key || p.BusinessDate != a.now.Format(time.DateOnly) || len(p.Devices) == 0 || len(p.Devices) > a.quota {
		return nil, bad("请检查设备、业务日和请求编号")
	}
	title, text, err := p.render()
	if err != nil {
		return nil, err
	}
	seen := map[string]int64{}
	var targets []target
	for _, t := range p.Devices {
		if !deviceFormat.MatchString(t.ID) || t.Version < 1 {
			return nil, bad("请检查设备引用")
		}
		if version, ok := seen[t.ID]; ok {
			if version != t.Version {
				return nil, conflict
			}
			continue
		}
		var valid int
		if err = a.tx.QueryRow("SELECT count(*) FROM devices WHERE family=? AND id=? AND version=? AND verified>0", a.family, t.ID, t.Version).Scan(&valid); err != nil {
			return nil, err
		}
		if valid != 1 {
			return nil, forbidden
		}
		seen[t.ID] = t.Version
		targets = append(targets, t)
	}
	if p.Template == testTemplate {
		if err = a.limit("test-gap:"+a.family, 15, 1); err != nil {
			return nil, err
		}
		if err = a.limit("test-day:"+a.family, 86400, 3); err != nil {
			return nil, err
		}
	}
	for range targets {
		if err = a.limit("all", 60, 120); err != nil {
			return nil, err
		}
	}
	res, err := a.tx.Exec("INSERT INTO requests VALUES(?,?,?,?,?) ON CONFLICT DO NOTHING", a.family, a.key, p.Template, p.BusinessDate, a.now.Unix())
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return nil, conflict
	}
	for _, t := range targets {
		if _, err = a.tx.Exec("INSERT INTO deliveries(family,request,device,version) VALUES(?,?,?,?)", a.family, a.key, t.ID, t.Version); err != nil {
			return nil, err
		}
	}
	a.after = func() error {
		for _, t := range targets {
			if err := a.service.deliver(a.family, p, t, title, text); err != nil {
				log.Print("delivery persistence error, no automatic resend")
				a.db.Exec("UPDATE deliveries SET result=CASE result WHEN 'sending' THEN 'unknown' ELSE 'interrupted' END WHERE family=? AND request=? AND device=? AND result IN ('queued','sending')", a.family, p.RequestID, t.ID)
			}
		}
		return nil
	}
	return object{"requestId": a.key}, nil
}

func (s *service) deliver(family string, p pushRequest, t target, title, text string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var data []byte
	err = tx.QueryRow(`SELECT ciphertext FROM devices d JOIN families f ON f.id=d.family
 WHERE f.enabled=1 AND d.family=? AND d.id=? AND d.version=? AND d.verified>0`, family, t.ID, t.Version).Scan(&data)
	if err != nil && err != sql.ErrNoRows {
		return err
	}
	if err == sql.ErrNoRows || s.now().In(shanghai).Format(time.DateOnly) != p.BusinessDate {
		if _, err = tx.Exec("UPDATE deliveries SET result='cancelled' WHERE family=? AND request=? AND device=? AND result='queued'", family, p.RequestID, t.ID); err != nil {
			return err
		}
		return tx.Commit()
	}
	token, err := s.unseal(data, bindingKey(family, t.ID, t.Version))
	if err != nil {
		return err
	}
	claim, err := tx.Exec("UPDATE deliveries SET result='sending' WHERE family=? AND request=? AND device=? AND result='queued'", family, p.RequestID, t.ID)
	if err != nil {
		return err
	}
	if n, _ := claim.RowsAffected(); n != 1 {
		return nil
	}
	if err = tx.Commit(); err != nil {
		return err
	}

	// A caller disconnect cannot turn a provider acceptance into a retry.
	state := s.reminder.Send(context.Background(), token, title, text, p.Template == testTemplate)
	tx, err = s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if state == "invalid_token" {
		if _, err = tx.Exec("DELETE FROM devices WHERE family=? AND id=? AND version=?", family, t.ID, t.Version); err != nil {
			return err
		}
	}
	if state == "project_error" {
		log.Print("check Huawei project settings and notification rights")
	}
	if _, err = tx.Exec("UPDATE deliveries SET result=? WHERE family=? AND request=? AND device=?", state, family, p.RequestID, t.ID); err != nil {
		return err
	}
	return tx.Commit()
}

type receipt struct {
	RequestID string `json:"requestId"`
	Status    string `json:"status"`
	Accepted  int    `json:"accepted"`
	Failed    int    `json:"failed"`
	Unknown   int    `json:"unknown"`
}

func (s *service) show(w http.ResponseWriter, family, id string) {
	rows, err := s.db.Query("SELECT result FROM deliveries WHERE family=? AND request=?", family, id)
	if err != nil {
		reject(w, err)
		return
	}
	defer rows.Close()
	out := receipt{RequestID: id}
	for rows.Next() {
		var state string
		if err = rows.Scan(&state); err != nil {
			reject(w, err)
			return
		}
		switch state {
		case "sending", "queued":
			out.Status = "processing"
		case "accepted":
			out.Accepted++
		case "unknown":
			out.Unknown++
		default:
			out.Failed++
		}
	}
	if err = rows.Err(); err != nil {
		reject(w, err)
		return
	}
	switch {
	case out.Status == "processing":
		respond(w, 202, out)
		return
	case out.Accepted+out.Failed+out.Unknown == 0:
		reject(w, notFound)
		return
	case out.Unknown > 0:
		out.Status = "unknown"
	case out.Failed == 0:
		out.Status = "provider_accepted"
	case out.Accepted > 0:
		out.Status = "partial"
	default:
		out.Status = "failed"
	}
	respond(w, 200, out)
}
